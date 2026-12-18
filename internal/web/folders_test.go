package web

import (
	"context"
	"encoding/json"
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
	op, project, dir, shell string
	argv                    []string
}

// fakeRunner mencatat panggilan; tidak menjalankan proses apa pun.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []runCall
	status  map[string]runner.Status
	err     error
	history []string
	live    chan string
	cancels int
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{status: map[string]runner.Status{}, live: make(chan string, 8)}
}

func (f *fakeRunner) rec(op, project, dir string, argv []string, shell string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, runCall{op, project, dir, shell, argv})
	return f.err
}

func (f *fakeRunner) Start(_ context.Context, p, d string, a []string, s string) error {
	return f.rec("start", p, d, a, s)
}
func (f *fakeRunner) Restart(_ context.Context, p, d string, a []string, s string) error {
	return f.rec("restart", p, d, a, s)
}
func (f *fakeRunner) Stop(_ context.Context, p string) error { return f.rec("stop", p, "", nil, "") }
func (f *fakeRunner) Status(_ context.Context, p string) runner.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.status[p]; ok {
		return st
	}
	return runner.Status{Project: p, State: runner.StateStopped}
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
	// Gate baru tanpa ProjectsRoot.
	cfgNoRoot := Gate(e.cfg, e.auth, e.svc, func(context.Context) ([]discover.Listener, error) { return e.scan, nil }, e.run, e.st)
	r := httptest.NewRequest("GET", "/api/folders", nil)
	r.AddCookie(c)
	w := httptest.NewRecorder()
	cfgNoRoot.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"external":true`) || strings.Contains(w.Body.String(), `"state"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestBlockedStateNotShareableFromUI(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "app")
	e.run.status["app"] = runner.Status{Project: "app", State: runner.StateBlocked, Port: 5173}
	// 5173 bind 0.0.0.0: tidak ada listener 127.0.0.1, probe menolak.
	for _, path := range []string{"/api/links", "/api/open"} {
		w := e.json("POST", path, `{"port":5173}`, c)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "port tidak tersedia") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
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
