// Package skills resolves the review skill of a round and reports run
// events and outcomes to Skael (§8.4, §14).
package skills

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/alternayte/sayso/internal/runner"
	"github.com/alternayte/sayso/internal/secrets"
	"github.com/alternayte/sayso/internal/settings"
	builtinskill "github.com/alternayte/sayso/skills"
)

// Skael secrets. The agent key reaches agent runs; the reporter key never
// leaves the API (§14.1, SI-01).
const (
	AgentKeySecret    = "skael.agent_key"
	ReporterKeySecret = "skael.reporter_key"
)

// FileReader reads a file of a repository at a commit. It returns found
// false when the file does not exist.
type FileReader func(ctx context.Context, path, ref string) (data []byte, found bool, err error)

// Resolver picks the review skill of a round (§8.4).
type Resolver struct {
	Settings *settings.Store
	Secrets  *secrets.Store
	// HTTP reaches Skael for the local pack.
	HTTP *http.Client
}

// Resolve returns the skill of a round: the repository's skill on the base
// commit, else the Skael set, else the built-in skill. A Skael skill
// carries the built-in files too, so the run can fall back to them when the
// pull fails (REQ-SKL-003).
func (r *Resolver) Resolve(ctx context.Context, read FileReader, skillPath, baseSHA, repoSet string) (runner.Skill, *runner.Skael, error) {
	if _, found, err := read(ctx, skillPath, baseSHA); err != nil {
		return runner.Skill{}, nil, err
	} else if found {
		return runner.Skill{Source: "repository", Name: nameOf(skillPath), Path: skillPath, Commit: baseSHA}, nil, nil
	}
	builtin, err := builtinskill.Builtin()
	if err != nil {
		return runner.Skill{}, nil, err
	}
	fallback := runner.Skill{Source: "builtin", Name: builtinskill.BuiltinName, Files: builtin}
	sk, err := r.skael(ctx, repoSet)
	if err != nil || sk == nil {
		return fallback, nil, err
	}
	fallback.Source, fallback.Name = "skael", sk.SkillName
	return fallback, sk, nil
}

// skael returns the Skael set of a repository, or nil when Skael is not
// configured or no set applies.
func (r *Resolver) skael(ctx context.Context, repoSet string) (*runner.Skael, error) {
	var url, def, skill string
	var hook bool
	var allowed []string
	for _, kv := range []struct {
		key string
		out any
	}{{settings.SkaelURL, &url}, {settings.SkaelDefaultSet, &def}, {settings.SkaelReviewSkill, &skill}, {settings.SkaelActivationHook, &hook}, {settings.SkaelAllowedSets, &allowed}} {
		if err := r.Settings.Decode(ctx, kv.key, kv.out); err != nil {
			return nil, err
		}
	}
	set := def
	if repoSet != "" && (repoSet == def || slices.Contains(allowed, repoSet)) {
		set = repoSet
	}
	if url == "" || set == "" {
		return nil, nil
	}
	if _, err := r.Secrets.Meta(ctx, AgentKeySecret); err != nil {
		return nil, errors.New("skael: the agent key is not set")
	}
	return &runner.Skael{URL: url, Set: set, SkillName: skill, Hook: hook}, nil
}

// AgentKey returns the Skael agent key for the run spec.
func (r *Resolver) AgentKey(ctx context.Context) (string, error) {
	return r.Secrets.Value(ctx, AgentKeySecret)
}

func nameOf(p string) string { return path.Base(path.Dir(p)) }

// maxBundleBytes limits the Skael bundle that the API reads.
const maxBundleBytes = 20 << 20

// PullSkael downloads the Skael set with the agent key and returns the
// files of the review skill by relative path and its version. A run pulls
// the set itself; the API pulls it only for the local pack.
func (r *Resolver) PullSkael(ctx context.Context, sk *runner.Skael) (map[string]string, string, error) {
	key, err := r.AgentKey(ctx)
	if err != nil {
		return nil, "", err
	}
	hc := r.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(sk.URL, "/")+"/api/sets/"+url.PathEscape(sk.Set)+"/bundle", nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("skael: bundle of set %s: status %d", sk.Set, res.StatusCode)
	}
	gz, err := gzip.NewReader(io.LimitReader(res.Body, maxBundleBytes))
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = gz.Close() }()
	root := ".agents/skills/" + sk.SkillName + "/"
	files := map[string]string{}
	version := ""
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(hdr.Name)
		switch {
		case name == ".agents/skills/manifest.json":
			var m struct {
				Skills []struct {
					Name    string `json:"name"`
					Version int    `json:"version"`
				} `json:"skills"`
			}
			if err := json.NewDecoder(tr).Decode(&m); err != nil {
				return nil, "", err
			}
			for _, s := range m.Skills {
				if s.Name == sk.SkillName {
					version = fmt.Sprint(s.Version)
				}
			}
		case strings.HasPrefix(name, root):
			b, err := io.ReadAll(tr)
			if err != nil {
				return nil, "", err
			}
			files[strings.TrimPrefix(name, root)] = string(b)
		}
	}
	if _, ok := files["SKILL.md"]; !ok {
		return nil, "", fmt.Errorf("skael: the set %s has no skill %s", sk.Set, sk.SkillName)
	}
	return files, version, nil
}
