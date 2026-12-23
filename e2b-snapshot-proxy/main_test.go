package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type mockSandboxManager struct {
	mu        sync.Mutex
	seq       int
	sandboxes map[string]map[string]any
}

func newMockSandboxManager() *mockSandboxManager {
	return &mockSandboxManager{
		sandboxes: make(map[string]map[string]any),
	}
}

func (m *mockSandboxManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-API-Key") != "test-key" {
		writeJSONError(w, http.StatusUnauthorized, "invalid api key")
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.seq++
		id := fmt.Sprintf("sbx-%03d", m.seq)
		info := map[string]any{
			"sandboxID":       id,
			"templateID":      body["templateID"],
			"envdAccessToken": "tok-" + id,
			"domain":          "sandbox.local",
			"cpuCount":        2,
			"memoryMB":        4096,
			"state":           "running",
			"metadata":        body["metadata"],
		}
		m.sandboxes[id] = info
		m.mu.Unlock()
		writeJSON(w, http.StatusCreated, info)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
		id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
		m.mu.Lock()
		info, ok := m.sandboxes[id]
		m.mu.Unlock()
		if !ok {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		writeJSON(w, http.StatusOK, info)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
		id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
		m.mu.Lock()
		delete(m.sandboxes, id)
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/connect"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/connect")
		m.mu.Lock()
		info, ok := m.sandboxes[id]
		m.mu.Unlock()
		if !ok {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		writeJSON(w, http.StatusOK, info)
	case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
		m.mu.Lock()
		list := make([]map[string]any, 0, len(m.sandboxes))
		for _, v := range m.sandboxes {
			list = append(list, v)
		}
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, list)
	default:
		writeJSONError(w, http.StatusNotFound, "mock route not found: "+r.URL.Path)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func handlerClient(h http.Handler) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}
}

func TestE2BSnapshotProxyFullLifecycle(t *testing.T) {
	jfsRoot := t.TempDir()
	mockMgr := newMockSandboxManager()

	var syncCalls int
	mockEnvdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/process.Process/Start":
			syncCalls++
			w.WriteHeader(http.StatusOK)
		case "/metrics":
			writeJSON(w, http.StatusOK, map[string]any{
				"cpu_count":    2,
				"cpu_used_pct": 18.5,
				"mem_used":     256000000,
				"mem_total":    4294967296,
				"disk_used":    1024000,
				"disk_total":   8589934592,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	backend, err := NewJuiceFSBackend(jfsRoot, "pv-sandbox-jfs", "juicefs", "cp")
	if err != nil {
		t.Fatalf("NewJuiceFSBackend: %v", err)
	}
	store, err := NewStateStore(filepath.Join(jfsRoot, ".e2b-proxy", "state.json"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	cfg := Config{
		UpstreamURL:      "http://mock-sandbox-manager.local",
		E2BDomain:        "sandbox.local",
		JuiceFSRoot:      jfsRoot,
		PVName:           "pv-sandbox-jfs",
		CloneMode:        "cp",
		AutoMountPattern: "-jfs",
		EnvdScheme:       "http",
		EnableGuestSync:  true,
	}
	proxy, err := NewProxyServer(cfg, backend, store, nil)
	if err != nil {
		t.Fatalf("NewProxyServer: %v", err)
	}
	proxy.httpCli = handlerClient(mockMgr)
	proxy.revProxy.Transport = proxy.httpCli.Transport
	proxy.envdCli = handlerClient(mockEnvdHandler)
	proxy.envdBaseURLFunc = func(sandboxID, domain string) string { return "http://mock-envd.local" }

	doReq := func(method, path string, body any) (*http.Response, []byte) {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "http://proxy.local"+path, rdr)
		req.Header.Set("X-API-Key", "test-key")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		resp := rec.Result()
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp, data
	}

	// 1. Create sandbox via /v2/sandboxes with auto-mount /workspace + custom /mnt/shared
	sharedCfg, _ := json.Marshal([]CsiVolumeMount{
		{PVName: "pv-sandbox-jfs", SubPath: "/shared/team-a", MountPath: "/mnt/shared", ReadOnly: false},
	})
	resp, data := doReq("POST", "/v2/sandboxes", map[string]any{
		"templateID": "dev-python-jfs",
		"timeout":    1800,
		"metadata": map[string]string{
			"task":           "t1",
			csiConfigMetaKey: string(sharedCfg),
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create sandbox expected 201, got %d: %s", resp.StatusCode, data)
	}
	var sbx1 map[string]any
	_ = json.Unmarshal(data, &sbx1)
	sbx1ID := sbx1["sandboxID"].(string)

	// Verify both /workspace (auto) and /mnt/shared (user) are preserved
	rec1, ok := store.GetSandbox(sbx1ID)
	if !ok || rec1.WorkspaceSubPath == "" {
		t.Fatalf("expected sandbox record with workspaceSubPath, got %+v", rec1)
	}
	if len(rec1.CSIMounts) != 2 {
		t.Fatalf("expected 2 CSI mounts (/workspace + /mnt/shared), got %+v", rec1.CSIMounts)
	}

	// Simulate Agent writing code into /workspace
	ws1Abs := filepath.Join(jfsRoot, strings.TrimPrefix(rec1.WorkspaceSubPath, "/"))
	if err := os.WriteFile(filepath.Join(ws1Abs, "main.py"), []byte("print('v1')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Create Snapshot
	resp, data = doReq("POST", "/sandboxes/"+sbx1ID+"/snapshots", map[string]any{
		"name":   "task-t1-v1",
		"memory": false,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create snapshot expected 201, got %d: %s", resp.StatusCode, data)
	}
	var snapResp map[string]any
	_ = json.Unmarshal(data, &snapResp)
	snapID := snapResp["snapshotID"].(string)
	if !strings.HasPrefix(snapID, "snap_") {
		t.Fatalf("unexpected snapshotID: %s", snapID)
	}
	if syncCalls == 0 {
		t.Fatalf("expected best-effort guest sync to be called")
	}

	// 3. List Snapshots (filter by sandboxID and name)
	resp, data = doReq("GET", "/snapshots?sandboxID="+sbx1ID+"&name=task-t1-v1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list snapshots expected 200, got %d: %s", resp.StatusCode, data)
	}
	var snaps []map[string]any
	_ = json.Unmarshal(data, &snaps)
	if len(snaps) != 1 || snaps[0]["snapshotID"] != snapID {
		t.Fatalf("unexpected snapshots list: %+v", snaps)
	}

	// 4. Fork TWO independent sandboxes: one by snapshotID, one by snapshot name
	resp, data = doReq("POST", "/sandboxes", map[string]any{"templateID": snapID, "timeout": 600})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("fork A expected 201, got %d: %s", resp.StatusCode, data)
	}
	var forkA map[string]any
	_ = json.Unmarshal(data, &forkA)
	forkAID := forkA["sandboxID"].(string)
	if forkA["templateID"] != "dev-python-jfs" {
		t.Fatalf("fork A should restore underlying template dev-python-jfs, got %v", forkA["templateID"])
	}

	resp, data = doReq("POST", "/sandboxes", map[string]any{"templateID": "task-t1-v1", "timeout": 600})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("fork B by name expected 201, got %d: %s", resp.StatusCode, data)
	}
	var forkB map[string]any
	_ = json.Unmarshal(data, &forkB)
	forkBID := forkB["sandboxID"].(string)

	recA, _ := store.GetSandbox(forkAID)
	recB, _ := store.GetSandbox(forkBID)
	wsAAbs := filepath.Join(jfsRoot, strings.TrimPrefix(recA.WorkspaceSubPath, "/"))
	wsBAbs := filepath.Join(jfsRoot, strings.TrimPrefix(recB.WorkspaceSubPath, "/"))

	// Verify both forks contain main.py == "print('v1')\n"
	gotA, _ := os.ReadFile(filepath.Join(wsAAbs, "main.py"))
	gotB, _ := os.ReadFile(filepath.Join(wsBAbs, "main.py"))
	if string(gotA) != "print('v1')\n" || string(gotB) != "print('v1')\n" {
		t.Fatalf("fork content mismatch: A=%q B=%q", gotA, gotB)
	}

	// Mutate fork A and verify fork B is isolated
	_ = os.WriteFile(filepath.Join(wsAAbs, "main.py"), []byte("print('forkA-modified')\n"), 0o644)
	gotB2, _ := os.ReadFile(filepath.Join(wsBAbs, "main.py"))
	if string(gotB2) != "print('v1')\n" {
		t.Fatalf("fork isolation broken: B=%q", gotB2)
	}

	// 5. Delete Snapshot -> forks remain intact
	resp, data = doReq("DELETE", "/snapshots/"+snapID, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete snapshot expected 204, got %d: %s", resp.StatusCode, data)
	}
	if backend.SnapshotExists(snapID) {
		t.Fatalf("snapshot dir should be removed")
	}
	if _, err := os.Stat(filepath.Join(wsBAbs, "main.py")); err != nil {
		t.Fatalf("deleting snapshot should not affect forked sandbox B: %v", err)
	}

	// 6. Metrics endpoint
	resp, data = doReq("GET", "/sandboxes/"+forkAID+"/metrics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics expected 200, got %d: %s", resp.StatusCode, data)
	}
	var metrics []map[string]any
	_ = json.Unmarshal(data, &metrics)
	if len(metrics) != 1 || metrics[0]["cpuUsedPct"] != 18.5 {
		t.Fatalf("unexpected metrics response: %s", data)
	}

	// 7. v2 connect passthrough
	resp, data = doReq("POST", "/v2/sandboxes/"+forkAID+"/connect", map[string]any{"timeout": 900})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("v2 connect expected 200, got %d: %s", resp.StatusCode, data)
	}

	// 8. Delete sandbox + healthz
	resp, _ = doReq("DELETE", "/sandboxes/"+sbx1ID, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete sandbox expected 204, got %d", resp.StatusCode)
	}
	resp, data = doReq("GET", "/healthz", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"backend":"juicefs"`) {
		t.Fatalf("unexpected healthz: %d %s", resp.StatusCode, data)
	}
}
