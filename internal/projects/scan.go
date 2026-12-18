// Package projects memindai folder project dan mendeteksi perintah untuk menjalankannya.
package projects

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// ErrNotFound berarti nama bukan project yang sah (tidak ada, tersembunyi, dikecualikan, atau keluar root).
var ErrNotFound = errors.New("project tidak ditemukan")

// Project adalah satu subfolder langsung dari root. Dir sudah lewat EvalSymlinks.
type Project struct {
	Name string
	Dir  string
}

// Scan mendaftar subfolder langsung root. Folder tersembunyi, nama di exclude,
// berkas biasa, dan symlink yang keluar dari root dilewati.
func Scan(root string, exclude []string) ([]Project, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(realRoot)
	if err != nil {
		return nil, err
	}
	var out []Project
	for _, e := range entries {
		if p, err := resolveName(realRoot, e.Name(), exclude); err == nil {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Resolve memeriksa satu nama project. Nama dengan pemisah path, "..", kosong,
// tersembunyi, atau ada di exclude ditolak dengan ErrNotFound.
func Resolve(root, name string, exclude []string) (Project, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return Project{}, err
	}
	return resolveName(realRoot, name, exclude)
}

func resolveName(realRoot, name string, exclude []string) (Project, error) {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") ||
		strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) ||
		slices.Contains(exclude, name) {
		return Project{}, ErrNotFound
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(realRoot, name))
	if err != nil {
		return Project{}, ErrNotFound
	}
	// Pakai pemisah path agar "/root-lain" tidak lolos sebagai anak dari "/root".
	if !strings.HasPrefix(dir, realRoot+string(filepath.Separator)) {
		return Project{}, ErrNotFound
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return Project{}, ErrNotFound
	}
	return Project{Name: name, Dir: dir}, nil
}
