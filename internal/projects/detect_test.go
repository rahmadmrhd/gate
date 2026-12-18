package projects

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	full := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(full), 0o755)
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func ids(cs []Command) []string {
	var o []string
	for _, c := range cs {
		o = append(o, c.ID)
	}
	return o
}

func TestDetectPackageJsonScriptsAndRunner(t *testing.T) {
	cases := map[string]string{"": "npm", "pnpm-lock.yaml": "pnpm", "yarn.lock": "yarn", "bun.lockb": "bun", "bun.lock": "bun"}
	for lock, runner := range cases {
		d := t.TempDir()
		write(t, d, "package.json", `{"scripts":{"build":"x","dev":"vite","preview":"vite preview"}}`)
		if lock != "" {
			write(t, d, lock, "")
		}
		cs := Detect(d)
		if !reflect.DeepEqual(ids(cs), []string{runner + ":dev", runner + ":preview"}) {
			t.Fatalf("%s: %v", lock, ids(cs))
		}
		if !reflect.DeepEqual(cs[0].Argv, []string{runner, "run", "dev"}) {
			t.Fatalf("argv %v", cs[0].Argv)
		}
	}
}

func TestDetectLaravel(t *testing.T) {
	d := t.TempDir()
	write(t, d, "artisan", "")
	write(t, d, "composer.json", `{"scripts":{"dev":"x","test":"y"}}`)
	cs := Detect(d)
	if !reflect.DeepEqual(ids(cs), []string{"composer:dev", "artisan:serve"}) {
		t.Fatalf("%v", ids(cs))
	}
	if !reflect.DeepEqual(cs[1].Argv, []string{"php", "artisan", "serve"}) {
		t.Fatalf("%v", cs[1].Argv)
	}
}

func TestDetectGoRustPythonRails(t *testing.T) {
	d := t.TempDir()
	for _, f := range []string{"go.mod", "Cargo.toml", "manage.py", "bin/rails"} {
		write(t, d, f, "")
	}
	write(t, d, "pyproject.toml", "[project]\nname='x'\n[project.scripts]\ndev = \"a:b\"\nother = \"c:d\"\n[tool.poetry.scripts]\nserve = \"e:f\"\n")
	cs := Detect(d)
	want := []string{"go:run", "cargo:run", "django:runserver", "python:dev", "python:serve", "rails:server"}
	if !reflect.DeepEqual(ids(cs), want) {
		t.Fatalf("%v", ids(cs))
	}
	if !reflect.DeepEqual(cs[2].Argv, []string{"python", "manage.py", "runserver"}) {
		t.Fatalf("%v", cs[2].Argv)
	}
}

func TestDetectBrokenJsonSkipped(t *testing.T) {
	d := t.TempDir()
	write(t, d, "package.json", "{rusak")
	write(t, d, "composer.json", "[")
	write(t, d, "go.mod", "")
	if got := ids(Detect(d)); !reflect.DeepEqual(got, []string{"go:run"}) {
		t.Fatalf("%v", got)
	}
}

func TestDetectEmptyFolder(t *testing.T) {
	if cs := Detect(t.TempDir()); len(cs) != 0 {
		t.Fatalf("%v", cs)
	}
}
