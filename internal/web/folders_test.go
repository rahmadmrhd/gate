package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"devgate/internal/discover"
	"devgate/internal/runner"
)

type runCall struct {
	op, project, dir, shell, commandID string
	argv                               []string
}

// fakeRunner mencatat panggilan; tidak menjalankan proses apa pun.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []runCall
	status  map[string]runner.Status
	ports   map[string]int // port tetap tersimpan (PortsOf)
	listen  map[string]int // satu port listen tersimpan (PortsOf)
	err     error
	statusN int                 // jumlah panggilan Status
	cmdIDN  int                 // jumlah panggilan CommandID
	allN    int                 // jumlah panggilan StatusAllWith
	allLs   []discover.Listener // snapshot listener yang diteruskan ke StatusAllWith
	allErr  error
	history []string
	live    chan string
	cancels int
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{status: map[string]runner.Status{}, ports: map[string]int{}, listen: map[string]int{}, live: make(chan string, 8)}
}

func (f *fakeRunner) rec(op, project, dir string, argv []string, shell, commandID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, runCall{op, project, dir, shell, commandID, argv})
	return f.err
}

func (f *fakeRunner) Start(_ context.Context, p, d string, a []string, s, id string) error {
	return f.rec("start", p, d, a, s, id)
}
func (f *fakeRunner) Restart(_ context.Context, p, d string, a []string, s, id string) error {
	return f.rec("restart", p, d, a, s, id)
}
func (f *fakeRunner) Stop(_ context.Context, p string) error {
	return f.rec("stop", p, "", nil, "", "")
}
func (f *fakeRunner) Status(_ context.Context, p string) runner.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusN++
	if st, ok := f.status[p]; ok {
		return st
	}
	return runner.Status{Project: p, State: runner.StateStopped}
}
func (f *fakeRunner) CommandID(p string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmdIDN++
	return f.status[p].CommandID
}
func (f *fakeRunner) StatusAllWith(ls []discover.Listener, scanErr error) map[string]runner.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allN++
	f.allLs, f.allErr = ls, scanErr
	out := make(map[string]runner.Status, len(f.status))
	for k, v := range f.status {
		out[k] = v
	}
	return out
}
func (f *fakeRunner) PortsOf(_ context.Context, p string) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	if port, ok := f.ports[p]; ok {
		out = append(out, port)
	}
	if port, ok := f.listen[p]; ok && (len(out) == 0 || out[0] != port) {
		out = append(out, port)
	}
	return out
}
func (f *fakeRunner) Subscribe(string) ([]string, <-chan string, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.history, f.live, func() { f.mu.Lock(); f.cancels++; f.mu.Unlock() }
}
func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}
func (f *fakeRunner) last() runCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

// mkProject membuat folder project di root dengan package.json berisi script dev.
func (e *gateEnv) mkProject(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(e.root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"scripts":{"dev":"vite"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	return real
}

func (e *gateEnv) customCount(t *testing.T, project string) int {
	t.Helper()
	ls, err := e.st.ListCustom(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	return len(ls)
}

func TestStartRejectsUnknownFolderAndTraversal(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	if err := os.MkdirAll(filepath.Join(e.root, ".wt", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"..%2Fetc", "a%2Fb", ".wt", ".hidden", "tidak-ada", "%2E%2E"} {
		w := e.json("POST", "/api/folders/"+name+"/start", `{"commandId":"npm:dev"}`, c)
		if w.Code != 404 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := e.json("POST", "/api/folders/a/b/start", `{"commandId":"npm:dev"}`, c); w.Code != 404 {
		t.Errorf("a/b: %d", w.Code)
	}
	for _, op := range []string{"stop", "restart", "custom"} {
		w := e.json("POST", "/api/folders/tidak-ada/"+op, `{"commandId":"npm:dev"}`, c)
		if w.Code != 404 {
			t.Errorf("%s: %d", op, w.Code)
		}
	}
	if w := e.json("GET", "/api/folders/tidak-ada/log", "", c); w.Code != 404 {
		t.Errorf("log: %d", w.Code)
	}
	if n := e.run.count(); n != 0 {
		t.Fatalf("runner dipanggil %d kali", n)
	}
}

func TestStartRejectsCommandText(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	w := e.json("POST", "/api/folders/app/start", `{"commandId":"npm:dev","command":"rm -rf /"}`, c)
	if w.Code != 400 {
		t.Fatalf("status %d", w.Code)
	}
	if w := e.json("POST", "/api/folders/app/start", `{"command":"rm -rf /"}`, c); w.Code != 400 {
		t.Fatalf("tanpa commandId: %d", w.Code)
	}
	if n := e.run.count(); n != 0 {
		t.Fatalf("runner dipanggil %d kali", n)
	}
}

func TestStartUnknownCommandID400(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.mkProject(t, "other")
	id, _ := e.st.AddCustom(context.Background(), "other", "x", "echo hi") // milik project lain
	for _, cid := range []string{"npm:build", "", "custom:abc", "custom:999", "custom:" + itoa(id), "sh -c id"} {
		if w := e.json("POST", "/api/folders/app/start", `{"commandId":"`+cid+`"}`, c); w.Code != 400 {
			t.Errorf("%q: %d", cid, w.Code)
		}
	}
	if n := e.run.count(); n != 0 {
		t.Fatalf("runner dipanggil %d kali", n)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestStartDetectedRunsArgvNoShell(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	dir := e.mkProject(t, "app")
	if w := e.json("POST", "/api/folders/app/start", `{"commandId":"npm:dev"}`, c); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got := e.run.last()
	if got.op != "start" || got.project != "app" || got.dir != dir || got.shell != "" || strings.Join(got.argv, " ") != "npm run dev" {
		t.Fatalf("panggilan salah: %+v", got)
	}
}

func TestStartCustomRunsViaShell(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	id, _ := e.st.AddCustom(context.Background(), "app", "tunnel", "echo hi && sleep 1")
	if w := e.json("POST", "/api/folders/app/start", `{"commandId":"custom:`+itoa(id)+`"}`, c); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got := e.run.last()
	if got.shell != "echo hi && sleep 1" || len(got.argv) != 0 {
		t.Fatalf("panggilan salah: %+v", got)
	}
}

func TestRestartEndpoint(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	if w := e.json("POST", "/api/folders/app/restart", `{"commandId":"npm:dev"}`, c); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := e.run.last(); got.op != "restart" || got.project != "app" || strings.Join(got.argv, " ") != "npm run dev" {
		t.Fatalf("panggilan salah: %+v", got)
	}
	if w := e.json("POST", "/api/folders/app/restart", `{"commandId":"npm:zzz"}`, c); w.Code != 400 {
		t.Fatalf("id salah: %d", w.Code)
	}
}

func TestStopIdempotent(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	for i := 0; i < 2; i++ {
		if w := e.json("POST", "/api/folders/app/stop", `{}`, c); w.Code != 200 {
			t.Fatalf("stop #%d: %d %s", i, w.Code, w.Body)
		}
	}
	if got := e.run.last(); got.op != "stop" || got.project != "app" {
		t.Fatalf("panggilan salah: %+v", got)
	}
	if w := e.json("POST", "/api/folders/app/stop", `{"x":1}`, c); w.Code != 400 {
		t.Fatalf("field asing: %d", w.Code)
	}
	if w := e.req("POST", "/api/folders/app/stop", `{}`, "text/plain", c); w.Code != 415 {
		t.Fatalf("non-JSON: %d", w.Code)
	}
}

func TestRunnerErrorsMapToStatus(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	cases := []struct {
		err  error
		want int
	}{
		{runner.ErrPortInUse, 409}, {runner.ErrAlreadyRunning, 409}, {runner.ErrMaxReached, 429},
	}
	for _, tc := range cases {
		e.run.err = tc.err
		w := e.json("POST", "/api/folders/app/start", `{"commandId":"npm:dev"}`, c)
		if w.Code != tc.want {
			t.Errorf("%v: %d", tc.err, w.Code)
		}
	}
}

func TestPortInUseReturns409(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.run.err = runner.ErrPortInUse
	w := e.json("POST", "/api/folders/app/start", `{"commandId":"npm:dev"}`, c)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "dipakai proses lain") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestCustomCreateRequiresPassword(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	for _, body := range []string{
		`{"name":"x","command":"echo hi"}`,
		`{"name":"x","command":"echo hi","password":"salah"}`,
	} {
		if w := e.json("POST", "/api/folders/app/custom", body, c); w.Code != 403 {
			t.Fatalf("%s: %d", body, w.Code)
		}
	}
	if n := e.customCount(t, "app"); n != 0 {
		t.Fatalf("tabel berubah: %d baris", n)
	}
	w := e.json("POST", "/api/folders/app/custom", `{"name":"x","command":"echo hi","password":"rahasia"}`, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "custom:") {
		t.Fatalf("benar: %d %s", w.Code, w.Body)
	}
	if n := e.customCount(t, "app"); n != 1 {
		t.Fatalf("baris: %d", n)
	}
}

func TestCustomValidation(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	bad := []string{
		`{"name":"","command":"x","password":"rahasia"}`,
		`{"name":"x","command":"","password":"rahasia"}`,
		`{"name":"` + strings.Repeat("a", 61) + `","command":"x","password":"rahasia"}`,
		`{"name":"x","command":"` + strings.Repeat("a", 2001) + `","password":"rahasia"}`,
		`{"name":"x","command":"a\u0000b","password":"rahasia"}`,
		`{"name":"x","command":"y","password":"rahasia","extra":1}`,
	}
	for _, b := range bad {
		if w := e.json("POST", "/api/folders/app/custom", b, c); w.Code != 400 {
			t.Errorf("%.60s: %d", b, w.Code)
		}
	}
	ok := `{"name":"` + strings.Repeat("a", 60) + `","command":"` + strings.Repeat("a", 2000) + `","password":"rahasia"}`
	if w := e.json("POST", "/api/folders/app/custom", ok, c); w.Code != 200 {
		t.Errorf("batas: %d", w.Code)
	}
}

func TestCustomUpdateDeleteRequirePassword(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	id, _ := e.st.AddCustom(context.Background(), "app", "lama", "echo lama")
	path := "/api/custom/" + itoa(id)

	for _, body := range []string{`{"name":"baru","command":"echo baru"}`, `{"name":"baru","command":"echo baru","password":"salah"}`} {
		if w := e.json("PUT", path, body, c); w.Code != 403 {
			t.Fatalf("PUT %s: %d", body, w.Code)
		}
	}
	for _, body := range []string{`{}`, `{"password":"salah"}`} {
		if w := e.json("DELETE", path, body, c); w.Code != 403 {
			t.Fatalf("DELETE %s: %d", body, w.Code)
		}
	}
	got, err := e.st.CustomByID(context.Background(), id)
	if err != nil || got.Name != "lama" || got.Command != "echo lama" {
		t.Fatalf("data berubah: %+v %v", got, err)
	}

	if w := e.json("PUT", path, `{"name":"baru","command":"echo baru","password":"rahasia"}`, c); w.Code != 200 {
		t.Fatalf("PUT benar: %d %s", w.Code, w.Body)
	}
	if got, _ := e.st.CustomByID(context.Background(), id); got.Name != "baru" || got.Command != "echo baru" {
		t.Fatalf("tidak berubah: %+v", got)
	}
	if w := e.json("PUT", "/api/custom/999", `{"name":"a","command":"b","password":"rahasia"}`, c); w.Code != 404 {
		t.Fatalf("PUT id tak ada: %d", w.Code)
	}
	if w := e.json("DELETE", "/api/custom/999", `{"password":"rahasia"}`, c); w.Code != 404 {
		t.Fatalf("DELETE id tak ada: %d", w.Code)
	}
	if w := e.json("DELETE", path, `{"password":"rahasia"}`, c); w.Code != 200 {
		t.Fatalf("DELETE benar: %d", w.Code)
	}
	if n := e.customCount(t, "app"); n != 0 {
		t.Fatalf("baris: %d", n)
	}
}

func TestCustomPasswordAttemptsRateLimited(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	body := `{"name":"x","command":"echo","password":"salah"}`
	for i := 0; i < 5; i++ {
		if w := e.json("POST", "/api/folders/app/custom", body, c); w.Code != 403 {
			t.Fatalf("percobaan %d: %d", i, w.Code)
		}
	}
	// percobaan ke-6 tetap ditolak walau password benar
	w := e.json("POST", "/api/folders/app/custom", `{"name":"x","command":"echo","password":"rahasia"}`, c)
	if w.Code != 429 {
		t.Fatalf("status %d", w.Code)
	}
	if n := e.customCount(t, "app"); n != 0 {
		t.Fatalf("tabel berubah: %d", n)
	}
}

func TestFoldersListIncludesCommandsAndCustom(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.mkProject(t, "zeta")
	if err := os.MkdirAll(filepath.Join(e.root, ".wt", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	id, _ := e.st.AddCustom(context.Background(), "app", "tunnel", "echo hi")
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateRunning, Port: 3001, PID: 42, Note: "catatan"}

	w := e.json("GET", "/api/folders", "", c)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var got []struct {
		Name     string `json:"name"`
		State    string `json:"state"`
		Port     int    `json:"port"`
		PID      int    `json:"pid"`
		Note     string `json:"note"`
		External bool   `json:"external"`
		Commands []struct {
			ID     string `json:"id"`
			Label  string `json:"label"`
			Custom bool   `json:"custom"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var app, zeta bool
	for _, f := range got {
		switch f.Name {
		case ".wt":
			t.Fatal("folder dikecualikan muncul")
		case "app":
			app = true
			if f.External || f.State != "running" || f.Port != 3001 || f.PID != 42 || f.Note != "catatan" || len(f.Commands) != 2 ||
				f.Commands[0].ID != "npm:dev" || f.Commands[0].Custom ||
				f.Commands[1].ID != "custom:"+itoa(id) || !f.Commands[1].Custom || f.Commands[1].Label != "tunnel" {
				t.Fatalf("app salah: %+v", f)
			}
		case "zeta":
			zeta = true
			if f.State != "stopped" || len(f.Commands) != 1 {
				t.Fatalf("zeta salah: %+v", f)
			}
		}
	}
	if !app || !zeta {
		t.Fatalf("folder hilang: %s", w.Body)
	}
}

func TestFoldersIncludesExternalListeners(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	// 3000 = listener manual; 3001 = milik folder "app" yang running; 5173 bind 0.0.0.0; 5432 diblokir.
	e.scan = append(e.scan, discover.Listener{Port: 3001, Addr: "127.0.0.1", Project: "/home/dev/projects/app", Cmd: "vite"})
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateRunning, Port: 3001}

	w := e.json("GET", "/api/folders", "", c)
	var got []struct {
		Name     string `json:"name"`
		Port     int    `json:"port"`
		Cmd      string `json:"cmd"`
		External bool   `json:"external"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	ext := map[int]string{}
	for _, f := range got {
		if f.External {
			ext[f.Port] = f.Name + "|" + f.Cmd
		}
	}
	if len(ext) != 1 || ext[3000] != "app-<b>a|next dev" {
		t.Fatalf("external salah: %v (%s)", ext, w.Body)
	}
}

func TestFoldersWithoutRootOnlyExternal(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app") // ada folder project di root lama
	scan := func(context.Context) ([]discover.Listener, error) { return e.scan, nil }

	// Sanity: dengan root, folder "app" muncul sebagai entri bernama state.
	if w := e.json("GET", "/api/folders", "", c); !strings.Contains(w.Body.String(), `"state"`) || !strings.Contains(w.Body.String(), `"name":"app"`) {
		t.Fatalf("sanity: folder app tidak muncul: %s", w.Body)
	}

	cfg := e.cfg // salinan; root dikosongkan hanya di salinan
	cfg.ProjectsRoot = ""
	h := Gate(cfg, e.auth, e.svc, scan, e.run, e.st)
	r := httptest.NewRequest("GET", "/api/folders", nil)
	r.AddCookie(c)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `"external":true`) || strings.Contains(body, `"state"`) || strings.Contains(body, `"name":"app"`) {
		t.Fatalf("%d %s", w.Code, body)
	}
}

func TestBlockedStateNotShareableFromUI(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	// 5173 bind 0.0.0.0 (ada di e.scan): runner melaporkan blocked, tak ada listener 127.0.0.1.
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateBlocked, Port: 5173, CommandID: "npm:dev"}

	w := e.json("GET", "/api/folders", "", c)
	var got []struct {
		Name  string `json:"name"`
		State string `json:"state"`
		Port  int    `json:"port"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, f := range got {
		if f.Name == "app" {
			found = true
			if f.State != "blocked" || f.Port != 5173 {
				t.Fatalf("state blocked tidak dikembalikan apa adanya: %+v", f)
			}
		}
	}
	if !found {
		t.Fatalf("folder app hilang: %s", w.Body)
	}
	for _, path := range []string{"/api/links", "/api/open"} {
		w := e.json("POST", path, `{"port":5173}`, c)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "port tidak tersedia") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestFoldersUsesStatusAllWithOnce(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	for _, n := range []string{"a", "b", "c", "d"} {
		e.mkProject(t, n)
	}
	scans := 0
	e.h = Gate(e.cfg, e.auth, e.svc, func(context.Context) ([]discover.Listener, error) { scans++; return e.scan, nil }, e.run, e.st)
	if w := e.json("GET", "/api/folders", "", c); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if e.run.allN != 1 || e.run.statusN != 0 || scans != 1 {
		t.Fatalf("StatusAllWith=%d Status=%d scan=%d, harus 1/0/1", e.run.allN, e.run.statusN, scans)
	}
}

func TestFoldersScanErrorStill200WithoutExternal(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.h = Gate(e.cfg, e.auth, e.svc, func(context.Context) ([]discover.Listener, error) { return nil, errScan }, e.run, e.st)
	w := e.json("GET", "/api/folders", "", c)
	if w.Code != 200 || strings.Contains(w.Body.String(), `"external":true`) || !strings.Contains(w.Body.String(), `"name":"app"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

var errScan = errors.New("scan gagal")

func TestFolderJSONCommandIDAndStoppedPort(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "run")
	e.mkProject(t, "mati")
	e.mkProject(t, "baru")
	e.run.status["run"] = runner.Status{Project: "run", State: runner.StateRunning, Port: 3001, CommandID: "npm:dev"}
	e.run.status["mati"] = runner.Status{Project: "mati", State: runner.StateStopped}
	e.run.ports["mati"] = 3002 // port tetap tersimpan walau stopped
	w := e.json("GET", "/api/folders", "", c)
	var got []struct {
		Name      string `json:"name"`
		State     string `json:"state"`
		Port      int    `json:"port"`
		CommandID string `json:"commandId"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	m := map[string]int{}
	cid := map[string]string{}
	for _, f := range got {
		m[f.Name], cid[f.Name] = f.Port, f.CommandID
	}
	if m["run"] != 3001 || m["mati"] != 3002 || m["baru"] != 0 {
		t.Fatalf("port salah: %v (%s)", m, w.Body)
	}
	if cid["run"] != "npm:dev" || cid["mati"] != "" || cid["baru"] != "" {
		t.Fatalf("commandId salah: %v", cid)
	}
}

func TestExitedStatusKeepsPortAndCommandID(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateExited, Port: 3005, CommandID: "npm:dev", ExitErr: "exit status 1"}
	w := e.json("GET", "/api/folders", "", c)
	if !strings.Contains(w.Body.String(), `"port":3005`) || !strings.Contains(w.Body.String(), `"commandId":"npm:dev"`) {
		t.Fatalf("%s", w.Body)
	}
}

func TestStartPassesCommandID(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	if w := e.json("POST", "/api/folders/app/start", `{"commandId":"npm:dev"}`, c); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := e.run.last(); got.commandID != "npm:dev" {
		t.Fatalf("commandID tak diteruskan: %+v", got)
	}
}

func TestRestartWithoutBodyUsesRunningCommand(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	id, _ := e.st.AddCustom(context.Background(), "app", "tunnel", "echo hi")
	cid := "custom:" + itoa(id)
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateRunning, Port: 3001, CommandID: cid}
	if w := e.json("POST", "/api/folders/app/restart", `{}`, c); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got := e.run.last()
	if got.op != "restart" || got.commandID != cid || got.shell != "echo hi" || len(got.argv) != 0 {
		t.Fatalf("restart harus memakai perintah yang sedang jalan: %+v", got)
	}
	// Q2: ID perintah dibaca tanpa Status (tanpa pindai `ss`).
	if e.run.cmdIDN != 1 || e.run.statusN != 0 {
		t.Fatalf("CommandID=%d Status=%d, harus 1/0", e.run.cmdIDN, e.run.statusN)
	}
	// commandId eksplisit tetap dihormati dan divalidasi.
	if w := e.json("POST", "/api/folders/app/restart", `{"commandId":"npm:dev"}`, c); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := e.run.last(); got.commandID != "npm:dev" {
		t.Fatalf("%+v", got)
	}
}

func TestRestartWithoutAnyCommand400(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app") // stopped, tak pernah jalan: CommandID kosong
	w := e.json("POST", "/api/folders/app/restart", `{}`, c)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "tidak ada perintah untuk dijalankan ulang") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if n := e.run.count(); n != 0 {
		t.Fatalf("runner dipanggil %d kali", n)
	}
}

func TestRestartStaleCommandID400(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	// custom yang sudah dihapus: ID di Status tak lagi ada, tetap lewat validasi findCommand.
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateRunning, CommandID: "custom:999"}
	if w := e.json("POST", "/api/folders/app/restart", `{}`, c); w.Code != 400 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if n := e.run.count(); n != 0 {
		t.Fatalf("runner dipanggil %d kali", n)
	}
}

func TestLogStreamRequiresLogin(t *testing.T) {
	e := newGate(t)
	e.mkProject(t, "app")
	if w := e.json("GET", "/api/folders/app/log", "", nil); w.Code != 401 {
		t.Fatalf("%d", w.Code)
	}
	if w := e.json("GET", "/api/folders/app/log", "", &http.Cookie{Name: "gate_owner", Value: "palsu"}); w.Code != 401 {
		t.Fatalf("%d", w.Code)
	}
}

// syncBuf: ResponseWriter aman-goroutine untuk menguji stream.
type syncBuf struct {
	mu   sync.Mutex
	hdr  http.Header
	code int
	buf  strings.Builder
}

func (s *syncBuf) Header() http.Header { return s.hdr }
func (s *syncBuf) WriteHeader(c int)   { s.mu.Lock(); s.code = c; s.mu.Unlock() }
func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}
func (s *syncBuf) Flush() {}
func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestLogStreamSendsHistoryThenLive(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.run.history = []string{"baris satu", "baris \"dua\"\\n"}

	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("GET", "/api/folders/app/log", nil).WithContext(ctx)
	r.AddCookie(c)
	w := &syncBuf{hdr: http.Header{}}
	done := make(chan struct{})
	go func() { e.h.ServeHTTP(w, r); close(done) }()

	waitFor := func(sub string) {
		t.Helper()
		for i := 0; i < 200; i++ {
			if strings.Contains(w.String(), sub) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("tidak muncul %q: %q", sub, w.String())
	}
	waitFor(`data: "baris \"dua\"\\n"`)
	e.run.live <- "baris baru\nsisipan"
	waitFor(`data: "baris baru\nsisipan"`)

	out := w.String()
	if strings.Index(out, `"baris satu"`) > strings.Index(out, `"baris baru`) {
		t.Fatalf("urutan salah: %q", out)
	}
	h := w.Header()
	if h.Get("Content-Type") != "text/event-stream" || h.Get("Cache-Control") != "no-store" || h.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("header: %v", h)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream tidak berhenti saat konteks dibatalkan")
	}
	e.run.mu.Lock()
	defer e.run.mu.Unlock()
	if e.run.cancels != 1 {
		t.Fatalf("cancel langganan dipanggil %d kali", e.run.cancels)
	}
}

func TestAppJSNoInnerHTML(t *testing.T) {
	for _, f := range []string{"ui/app.js", "ui/index.html"} {
		b, err := uiFS.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "onclick=", "eval("} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s memakai %s", f, bad)
			}
		}
	}
}

// openStream memulai stream log di goroutine; mengembalikan writer, pembatal, dan kanal selesai.
func (e *gateEnv) openStream(c *http.Cookie) (*syncBuf, context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("GET", "/api/folders/app/log", nil).WithContext(ctx)
	r.AddCookie(c)
	w := &syncBuf{hdr: http.Header{}}
	done := make(chan struct{})
	go func() { e.h.ServeHTTP(w, r); close(done) }()
	return w, cancel, done
}

func waitStr(t *testing.T, w *syncBuf, sub string) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if strings.Contains(w.String(), sub) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("tidak muncul %q: %q", sub, w.String())
}

func TestLogStreamStopsAfterLogout(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	w, cancel, done := e.openStream(c)
	defer cancel()
	waitStr(t, w, ": ok")
	e.run.live <- "sebelum logout"
	waitStr(t, w, "sebelum logout")

	if lw := e.json("POST", "/api/logout", `{}`, c); lw.Code != 200 {
		t.Fatalf("logout %d", lw.Code)
	}
	e.run.live <- "sesudah logout"
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream tidak berhenti setelah logout")
	}
	if strings.Contains(w.String(), "sesudah logout") {
		t.Fatalf("baris terkirim setelah logout: %q", w.String())
	}
}

func TestLogStreamLimit16(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	var cancels []context.CancelFunc
	var dones []<-chan struct{}
	for i := 0; i < maxLogStreams; i++ {
		w, cancel, done := e.openStream(c)
		cancels, dones = append(cancels, cancel), append(dones, done)
		waitStr(t, w, ": ok")
	}
	if w := e.json("GET", "/api/folders/app/log", "", c); w.Code != 429 || !strings.Contains(w.Body.String(), "terlalu banyak stream log") {
		t.Fatalf("stream ke-17: %d %s", w.Code, w.Body)
	}
	// Melepas satu stream membebaskan slotnya.
	cancels[0]()
	<-dones[0]
	w, cancel, _ := e.openStream(c)
	waitStr(t, w, ": ok")
	cancel()
	for _, cn := range cancels[1:] {
		cn()
	}
	for _, d := range dones[1:] {
		<-d
	}
}

// Butir 1: stopped/exited -> ports memuat port tetap DAN port listen tersimpan; port tampilan = port tetap.
func TestFolderJSONPortsIncludeLastListenWhenStopped(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "mati")
	e.mkProject(t, "jalan")
	e.mkProject(t, "baru")
	e.run.ports["mati"], e.run.listen["mati"] = 3002, 3010
	e.run.status["jalan"] = runner.Status{Project: "jalan", State: runner.StateRunning, Port: 3020}
	e.run.ports["jalan"], e.run.listen["jalan"] = 3002, 3010 // diabaikan saat running: hanya port yang sedang listen
	w := e.json("GET", "/api/folders", "", c)
	var got []struct {
		Name  string `json:"name"`
		Port  int    `json:"port"`
		Ports []int  `json:"ports"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	m := map[string][]int{}
	port := map[string]int{}
	for _, f := range got {
		m[f.Name], port[f.Name] = f.Ports, f.Port
	}
	if len(m["mati"]) != 2 || m["mati"][0] != 3002 || m["mati"][1] != 3010 || port["mati"] != 3002 {
		t.Fatalf("mati: ports=%v port=%d (%s)", m["mati"], port["mati"], w.Body)
	}
	if len(m["jalan"]) != 1 || m["jalan"][0] != 3020 {
		t.Fatalf("jalan: %v", m["jalan"])
	}
	if m["baru"] == nil || len(m["baru"]) != 0 {
		t.Fatalf("baru harus [] (bukan null): %s", w.Body)
	}
}

func TestRunnerClosedIs503(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.run.err = runner.ErrClosed
	w := e.json("POST", "/api/folders/app/start", `{"commandId":"npm:dev"}`, c)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// Putaran 6 (I1): port KEDUA milik project yang running tetap tampil sebagai baris yang bisa dibuka/dibagikan
// (baris manual dengan ports=[port] sendiri), bukan disembunyikan; port utamanya tidak muncul ganda.
func TestSecondPortOfRunningProjectShownAsOpenableRow(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateRunning, Port: 3001}
	e.scan = []discover.Listener{
		{Port: 3001, Addr: "127.0.0.1", PID: 1, Project: "/x/app"},
		{Port: 3050, Addr: "127.0.0.1", PID: 1, Project: "/x/app"},
		{Port: 3060, Addr: "127.0.0.1", PID: 2, Project: "/x/lain"},
	}
	w := e.json("GET", "/api/folders", "", c)
	var got []struct {
		Name     string `json:"name"`
		Port     int    `json:"port"`
		Ports    []int  `json:"ports"`
		External bool   `json:"external"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	ext := map[int][]int{}
	for _, f := range got {
		if f.External {
			ext[f.Port] = f.Ports
		}
	}
	if _, dup := ext[3001]; dup {
		t.Fatalf("port utama 3001 tidak boleh muncul ganda sebagai manual: %s", w.Body)
	}
	for _, p := range []int{3050, 3060} {
		if ps := ext[p]; len(ps) != 1 || ps[0] != p {
			t.Fatalf("port %d harus tampil sebagai baris manual yang bisa dibuka/dibagikan dengan ports=[%d]: %v (%s)", p, p, ps, w.Body)
		}
	}
}

// Putaran 12, K1: "Cabut semua akses" pada project stopped/exited MELEWATI port tetap/riwayat yang kini dipakai
// proses lain; port yang dilewati dilaporkan di skippedPorts (dengan nama folder pemakainya).
func TestStoppedProjectSkipsPortsInUseByOthers(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	for _, n := range []string{"mati", "habis", "semua", "jalan", "baru", "tengah"} {
		e.mkProject(t, n)
	}
	e.run.ports["mati"], e.run.listen["mati"] = 3002, 3010 // 3010 dipakai project lain
	e.run.status["habis"] = runner.Status{Project: "habis", State: runner.StateExited}
	e.run.ports["habis"], e.run.listen["habis"] = 3020, 3021   // 3020 listen di 0.0.0.0: bukan baris manual, TIDAK dilewati (K3)
	e.run.ports["tengah"], e.run.listen["tengah"] = 3060, 3061 // 3060: dua soket, yang pertama tanpa nama (Q5); 3061 hanya ::1
	e.run.ports["semua"], e.run.listen["semua"] = 3030, 3031   // keduanya dipakai
	e.run.status["jalan"] = runner.Status{Project: "jalan", State: runner.StateRunning, Port: 3040}
	e.scan = []discover.Listener{
		{Port: 3010, Addr: "127.0.0.1", PID: 7, Project: "/x/lain"},
		{Port: 3020, Addr: "0.0.0.0", PID: 8},    // cwd tak terbaca; bukan loopback IPv4
		{Port: 3060, Addr: "127.0.0.1", PID: 11}, // cwd tak terbaca
		{Port: 3060, Addr: "127.0.0.1", PID: 12, Project: "/x/nama"},
		{Port: 3061, Addr: "::1", PID: 13, Project: "/x/lain"},
		{Port: 3030, Addr: "127.0.0.1", PID: 9, Project: "/x/lain"},
		{Port: 3031, Addr: "127.0.0.1", PID: 9, Project: "/x/lain"},
		{Port: 3040, Addr: "127.0.0.1", PID: 10, Project: "/x/jalan"},
	}
	w := e.json("GET", "/api/folders", "", c)
	var got []struct {
		Name    string `json:"name"`
		Port    int    `json:"port"`
		Ports   []int  `json:"ports"`
		Skipped []struct {
			Port int    `json:"port"`
			By   string `json:"by"`
		} `json:"skippedPorts"`
		External bool `json:"external"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	by := map[string]int{}
	for i, f := range got {
		if !f.External {
			by[f.Name] = i
		}
	}
	chk := func(name string, port int, ports []int, skipped map[int]string) {
		t.Helper()
		f := got[by[name]]
		if f.Port != port || len(f.Ports) != len(ports) || len(f.Skipped) != len(skipped) {
			t.Fatalf("%s: port=%d ports=%v skipped=%v (%s)", name, f.Port, f.Ports, f.Skipped, w.Body)
		}
		for i, p := range ports {
			if f.Ports[i] != p {
				t.Fatalf("%s: ports=%v, mau %v", name, f.Ports, ports)
			}
		}
		for _, s := range f.Skipped {
			if skipped[s.Port] != s.By {
				t.Fatalf("%s: skipped=%v, mau %v", name, f.Skipped, skipped)
			}
		}
	}
	chk("mati", 3002, []int{3002}, map[int]string{3010: "lain"})
	chk("habis", 3020, []int{3020, 3021}, map[int]string{})
	chk("tengah", 3060, []int{3061}, map[int]string{3060: "nama"})
	chk("semua", 3030, []int{}, map[int]string{3030: "lain", 3031: "lain"})
	chk("jalan", 3040, []int{3040}, map[int]string{})
	chk("baru", 0, []int{}, map[int]string{})
	if !strings.Contains(w.Body.String(), `"skippedPorts":[]`) {
		t.Fatalf("skippedPorts harus [] (bukan null): %s", w.Body)
	}
	// Port yang dilewati tetap bisa dicabut lewat baris manualnya sendiri.
	if !strings.Contains(w.Body.String(), `"external":true`) {
		t.Fatalf("listener lain harus tampil sebagai baris manual: %s", w.Body)
	}
}

// Scan gagal: tak ada yang dilewati (perilaku lama, tidak ada data untuk memutuskan).
func TestStoppedProjectSkipsNothingWhenScanFails(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "mati")
	e.run.ports["mati"], e.run.listen["mati"] = 3002, 3010
	e.h = Gate(e.cfg, e.auth, e.svc, func(context.Context) ([]discover.Listener, error) { return nil, errScan }, e.run, e.st)
	w := e.json("GET", "/api/folders", "", c)
	if !strings.Contains(w.Body.String(), `"ports":[3002,3010]`) || !strings.Contains(w.Body.String(), `"skippedPorts":[]`) {
		t.Fatalf("scan gagal harus mempertahankan semua port: %s", w.Body)
	}
}

// Putaran 13, G2: satu snapshot listener per request /api/folders dipakai untuk status, port yang dilewati,
// dan baris manual (scan dipanggil tepat 1x dan hasilnya yang sama diteruskan ke runner).
func TestFoldersUsesSingleListenerSnapshot(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "mati")
	e.run.ports["mati"] = 3002
	snap := []discover.Listener{{Port: 3002, Addr: "127.0.0.1", PID: 5, Project: "/x/lain"}, {Port: 3050, Addr: "127.0.0.1", PID: 6, Project: "/x/man"}}
	var calls int
	e.h = Gate(e.cfg, e.auth, e.svc, func(context.Context) ([]discover.Listener, error) {
		calls++
		return snap, nil
	}, e.run, e.st)
	w := e.json("GET", "/api/folders", "", c)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if calls != 1 {
		t.Fatalf("scan dipanggil %d kali per request, mau 1", calls)
	}
	if len(e.run.allLs) != 2 || e.run.allLs[0].Port != 3002 || e.run.allErr != nil {
		t.Fatalf("snapshot yang sama harus diteruskan ke runner: %+v %v", e.run.allLs, e.run.allErr)
	}
	if !strings.Contains(w.Body.String(), `"by":"lain"`) || !strings.Contains(w.Body.String(), `"port":3050`) {
		t.Fatalf("skipped dan baris manual harus dari snapshot yang sama: %s", w.Body)
	}
}
