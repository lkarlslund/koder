package assets

import (
	"embed"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

//go:embed defaults/**
var defaultsFS embed.FS

// DefaultContent returns one embedded managed default by target path.
func DefaultContent(target string) ([]byte, error) {
	target = filepath.ToSlash(filepath.Clean(strings.TrimSpace(target)))
	if target == "." || target == "" || strings.HasPrefix(target, "../") || target == ".." {
		return nil, fmt.Errorf("invalid default asset target %q", target)
	}
	content, err := defaultsFS.ReadFile("defaults/" + target)
	if err != nil {
		return nil, fmt.Errorf("read embedded default %s: %w", target, err)
	}
	return content, nil
}

// IsDefaultSkill reports whether Koder ships a skill in the directory name,
// so a skill someone else put in the managed skills folder is not taken
// for one of Koder's own.
func IsDefaultSkill(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return false
	}
	_, err := fs.Stat(defaultsFS, "defaults/skills/"+name+"/SKILL.md")
	return err == nil
}

// UserDefaults returns the embedded defaults managed under the configured asset root.
func UserDefaults() ([]Asset, error) {
	var out []Asset
	err := fs.WalkDir(defaultsFS, "defaults", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		content, err := defaultsFS.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read embedded default %s: %w", path, err)
		}
		target := strings.TrimPrefix(filepath.ToSlash(path), "defaults/")
		out = append(out, Asset{
			ID:      target,
			Target:  target,
			Content: content,
			Mode:    0o644,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortAssets(out)
	return out, nil
}
