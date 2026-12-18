package projects

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Command adalah perintah terdeteksi: ID stabil, label untuk UI, argv tanpa shell.
type Command struct {
	ID    string
	Label string
	Argv  []string
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

func cmd(id string, argv ...string) Command {
	return Command{ID: id, Label: strings.Join(argv, " "), Argv: argv}
}

// Detect membaca folder dan mengembalikan perintah yang dikenali. Tidak di-cache.
// File JSON rusak hanya melewati sumbernya.
func Detect(dir string) []Command {
	var out []Command

	if names := scriptNames(dir, "package.json", []string{"dev", "start", "serve", "preview"}); len(names) > 0 {
		runner := nodeRunner(dir)
		for _, s := range names {
			out = append(out, cmd(runner+":"+s, runner, "run", s))
		}
	}
	for _, s := range scriptNames(dir, "composer.json", []string{"dev", "serve"}) {
		out = append(out, cmd("composer:"+s, "composer", "run", s))
	}
	if exists(dir, "artisan") {
		out = append(out, cmd("artisan:serve", "php", "artisan", "serve"))
	}
	if exists(dir, "go.mod") {
		out = append(out, cmd("go:run", "go", "run", "."))
	}
	if exists(dir, "Cargo.toml") {
		out = append(out, cmd("cargo:run", "cargo", "run"))
	}
	if exists(dir, "manage.py") {
		out = append(out, cmd("django:runserver", "python", "manage.py", "runserver"))
	}
	out = append(out, pyprojectCommands(dir)...)
	if exists(dir, "bin/rails") {
		out = append(out, cmd("rails:server", "bin/rails", "server"))
	}
	return out
}

func nodeRunner(dir string) string {
	switch {
	case exists(dir, "bun.lock") || exists(dir, "bun.lockb"):
		return "bun"
	case exists(dir, "pnpm-lock.yaml"):
		return "pnpm"
	case exists(dir, "yarn.lock"):
		return "yarn"
	}
	return "npm"
}

// scriptNames mengembalikan nama script (urutan want) yang ada di bagian "scripts" file JSON.
func scriptNames(dir, file string, want []string) []string {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return nil
	}
	var doc struct {
		Scripts map[string]json.RawMessage `json:"scripts"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil
	}
	var out []string
	for _, w := range want {
		if _, ok := doc.Scripts[w]; ok {
			out = append(out, w)
		}
	}
	return out
}

// pyprojectCommands mencocokkan teks sederhana (bukan parser TOML penuh):
// kunci dev/serve di bawah [project.scripts] atau [tool.poetry.scripts].
func pyprojectCommands(dir string) []Command {
	b, err := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	if err != nil {
		return nil
	}
	var out []Command
	seen := map[string]bool{}
	section := ""
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = strings.Trim(line, "[] ")
			continue
		}
		if section != "project.scripts" && section != "tool.poetry.scripts" {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		key = strings.Trim(strings.TrimSpace(key), `"'`)
		if !ok || (key != "dev" && key != "serve") || seen[key] {
			continue
		}
		seen[key] = true
		runner := []string{"uv", "run", key}
		if section == "tool.poetry.scripts" {
			runner = []string{"poetry", "run", key}
		}
		out = append(out, cmd("python:"+key, runner...))
	}
	return out
}
