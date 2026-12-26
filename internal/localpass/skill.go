package localpass

import (
	"bytes"
	"embed"
	"os"
	"path/filepath"
)

//go:embed skill/sayso-review/SKILL.md
var skillFS embed.FS

// SkillName is the name of the local pass skill.
const SkillName = "sayso-review"

// Skill returns the text of the embedded skill.
func Skill() []byte {
	b, err := skillFS.ReadFile("skill/sayso-review/SKILL.md")
	if err != nil {
		panic(err)
	}
	return b
}

// skillDirs are the user skill folders of the coding agents: Claude Code
// reads ~/.claude/skills, and Codex and Cursor read ~/.agents/skills.
func skillDirs() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return []string{filepath.Join(home, ".claude", "skills", SkillName), filepath.Join(home, ".agents", "skills", SkillName)}, nil
}

// InstallSkill writes the skill to each user skill folder and returns the
// files that it wrote.
func InstallSkill() ([]string, error) {
	dirs, err := skillDirs()
	if err != nil {
		return nil, err
	}
	var wrote []string
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return wrote, err
		}
		p := filepath.Join(d, "SKILL.md")
		if err := writeAtomic(p, Skill(), 0o644); err != nil {
			return wrote, err
		}
		wrote = append(wrote, p)
	}
	return wrote, nil
}

// RefreshSkill writes the skill again where an older version of it is
// installed, so that a new binary updates the skill.
func RefreshSkill() error {
	dirs, err := skillDirs()
	if err != nil {
		return err
	}
	for _, d := range dirs {
		p := filepath.Join(d, "SKILL.md")
		b, err := os.ReadFile(p)
		if err != nil || bytes.Equal(b, Skill()) {
			continue
		}
		if err := writeAtomic(p, Skill(), 0o644); err != nil {
			return err
		}
	}
	return nil
}
