package localpass

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// loginTimeout is how long sayso login waits for the approval in the
// browser.
const loginTimeout = 5 * time.Minute

func random() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Login signs the CLI in to an instance. It opens the approval page in the
// browser and waits on a loopback port for the one-time code, then swaps
// the code and its verifier for a personal token.
func Login(ctx context.Context, instance string, out io.Writer) (Credentials, error) {
	instance = strings.TrimRight(instance, "/")
	u, err := url.Parse(instance)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Credentials{}, fmt.Errorf("the instance %q is not an http or https URL", instance)
	}
	verifier, err := random()
	if err != nil {
		return Credentials{}, err
	}
	state, err := random()
	if err != nil {
		return Credentials{}, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Credentials{}, err
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	name, _ := os.Hostname()
	if name == "" {
		name = "sayso CLI"
	}
	codes := make(chan string, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 || q.Get("code") == "" {
			http.Error(w, "This sign-in does not match the sayso login that waits. Run sayso login again.", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "The sayso CLI is signed in. You can close this tab.\n")
		select {
		case codes <- q.Get("code"):
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	approve := instance + "/cli/authorize?" + url.Values{"port": {fmt.Sprint(port)}, "state": {state}, "challenge": {challenge}, "name": {name}}.Encode()
	_, _ = fmt.Fprintf(out, "Open this page to approve the sign-in:\n\n  %s\n\n", approve)
	openBrowser(approve)
	_, _ = fmt.Fprintln(out, "Waiting for the approval. On a machine with no browser, create a token on the My tokens page and set SAYSO_URL and SAYSO_TOKEN.")

	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	var code string
	select {
	case code = <-codes:
	case <-ctx.Done():
		return Credentials{}, errors.New("no approval arrived: run sayso login again")
	}
	c := &Client{URL: instance}
	var tok struct {
		Token string `json:"token"`
		Login string `json:"login"`
	}
	if _, _, err := c.do(ctx, http.MethodPost, "/api/v1/cli/token", nil, map[string]string{"code": code, "verifier": verifier}, &tok); err != nil {
		return Credentials{}, err
	}
	return Credentials{URL: instance, Token: tok.Token, Login: tok.Login}, nil
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	cmd.Stdout, cmd.Stderr = nil, nil
	if err := cmd.Start(); err == nil {
		go func() { _ = cmd.Wait() }()
	}
}
