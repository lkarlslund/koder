package browserext

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
)

// Files returns the extension's files, with a config.json that points it at
// koderURL and carries the pairing token, so a downloaded copy connects
// without being set up.
func Files(koderURL, token string) (map[string][]byte, error) {
	files := map[string][]byte{}
	root, err := fs.Sub(extensionFiles, "chrome")
	if err != nil {
		return nil, err
	}
	err = fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(root, name)
		if err != nil {
			return err
		}
		files[name] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	config, err := json.MarshalIndent(map[string]string{"koderURL": koderURL, "token": token}, "", "  ")
	if err != nil {
		return nil, err
	}
	files["config.json"] = append(config, '\n')
	return files, nil
}

// Zip returns the extension as a zip archive with one folder, koder-chrome,
// to unpack and load in chrome://extensions.
func Zip(koderURL, token string) ([]byte, error) {
	files, err := Files(koderURL, token)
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

// WriteDir writes the extension into dir, to load unpacked.
func WriteDir(dir, koderURL, token string) error {
	files, err := Files(koderURL, token)
	if err != nil {
		return err
	}
	for name, data := range files {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func sortedNames(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
