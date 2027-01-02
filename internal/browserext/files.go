package browserext

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
)

// Build identifies the extension built into this Koder: a hash of its
// files. Each copy carries it as the manifest's version_name, and sends it
// when it connects, so Koder can tell a copy from an older Koder.
func Build() string {
	return embedded().build
}

var embedded = sync.OnceValue(func() (out struct {
	files map[string][]byte
	build string
	err   error
}) {
	out.files = map[string][]byte{}
	out.err = fs.WalkDir(extensionFiles, "chrome", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := extensionFiles.ReadFile(name)
		if err != nil {
			return err
		}
		out.files[name[len("chrome/"):]] = data
		return nil
	})
	hash := sha256.New()
	for _, name := range sortedNames(out.files) {
		hash.Write([]byte(name))
		hash.Write([]byte{0})
		hash.Write(out.files[name])
		hash.Write([]byte{0})
	}
	out.build = hex.EncodeToString(hash.Sum(nil))[:12]
	return out
})

// Files returns the extension's files, with a config.json that points it at
// koderURL and carries the pairing token, so a downloaded copy connects
// without being set up. A managed copy is the one Koder keeps in its own
// folder and rewrites when it is upgraded; Koder asks it to reload itself
// when it connects with an older build.
func Files(koderURL, token string, managed bool) (map[string][]byte, error) {
	return filesWithBuild(koderURL, token, managed, Build())
}

func filesWithBuild(koderURL, token string, managed bool, build string) (map[string][]byte, error) {
	source := embedded()
	if source.err != nil {
		return nil, source.err
	}
	files := make(map[string][]byte, len(source.files)+1)
	for name, data := range source.files {
		files[name] = data
	}
	var manifest map[string]any
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		return nil, errors.New("the extension's manifest.json is not valid JSON")
	}
	manifest["version_name"] = build
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	files["manifest.json"] = append(data, '\n')
	config, err := json.MarshalIndent(map[string]any{"koderURL": koderURL, "token": token, "managed": managed}, "", "  ")
	if err != nil {
		return nil, err
	}
	files["config.json"] = append(config, '\n')
	return files, nil
}

// Zip returns the extension as a zip archive with one folder, koder-chrome,
// to unpack and load in chrome://extensions.
func Zip(koderURL, token string) ([]byte, error) {
	files, err := Files(koderURL, token, false)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	for _, name := range sortedNames(files) {
		w, err := archive.Create(path.Join("koder-chrome", name))
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteDir writes the extension into dir, to load unpacked, and removes
// files an older copy had there.
func WriteDir(dir, koderURL, token string, managed bool) error {
	files, err := Files(koderURL, token, managed)
	if err != nil {
		return err
	}
	return writeFiles(dir, files)
}

func writeFiles(dir string, files map[string][]byte) error {
	for name, data := range files {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if current, err := os.ReadFile(target); err == nil && bytes.Equal(current, data) {
			continue
		}
		// Chrome may read a file while Koder writes it, so each file is
		// replaced whole.
		tmp := target + ".new"
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, target); err != nil {
			return err
		}
	}
	return filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		if _, keep := files[filepath.ToSlash(rel)]; !keep {
			return os.Remove(name)
		}
		return nil
	})
}

func sortedNames(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
