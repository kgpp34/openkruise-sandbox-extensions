package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	csiConfigMetaKey = "e2b.agents.kruise.io/csi-volume-config"
)

type Config struct {
	ListenAddr       string
	UpstreamURL      string
	DataGatewayURL   string // e.g. http://sandbox-gateway.sandbox-system.svc.cluster.local:7788
	E2BDomain        string
	Namespace        string
	JuiceFSRoot      string
	PVName           string
	JuiceFSBin       string
	CloneMode        string // juicefs | auto | cp
	AutoMountPattern string // comma-separated template prefixes/substrings that auto-mount /workspace, e.g. "-jfs" or "*"
	EnvdScheme       string // https (default) or http (for local tests)
	EnvdInsecureTLS  bool
	EnableGuestSync  bool
}

func loadConfig() Config {
	return Config{
		ListenAddr:       envOr("LISTEN_ADDR", ":8080"),
		UpstreamURL:      strings.TrimRight(envOr("UPSTREAM_URL", "http://sandbox-manager.sandbox-system.svc.cluster.local:8080"), "/"),
		DataGatewayURL:   strings.TrimRight(envOr("DATA_GATEWAY_URL", "http://sandbox-gateway.sandbox-system.svc.cluster.local:7788"), "/"),
		E2BDomain:        envOr("E2B_DOMAIN", "sandbox.local"),
		Namespace:        envOr("SANDBOX_NAMESPACE", "sandbox-system"),
		JuiceFSRoot:      envOr("JUICEFS_ROOT", "/mnt/jfs"),
		PVName:           envOr("PV_NAME", "pv-sandbox-jfs"),
		JuiceFSBin:       envOr("JUICEFS_BIN", "juicefs"),
		CloneMode:        envOr("CLONE_MODE", "juicefs"),
		AutoMountPattern: envOr("AUTO_MOUNT_TEMPLATES", "-jfs"),
		EnvdScheme:       envOr("ENVD_SCHEME", "https"),
		EnvdInsecureTLS:  envOr("ENVD_INSECURE_TLS", "true") == "true",
		EnableGuestSync:  envOr("ENABLE_GUEST_SYNC", "true") == "true",
	}
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

type ProxyServer struct {
	cfg      Config
	backend  SnapshotBackend
	store    *StateStore
	k8s      *K8sLiteClient
	upstream *url.URL
	revProxy *httputil.ReverseProxy
	httpCli  *http.Client
	envdCli  *http.Client
	// Optional hook for tests to override envd base URL
	envdBaseURLFunc func(sandboxID, domain string) string
}

func NewProxyServer(cfg Config, backend SnapshotBackend, store *StateStore, k8s *K8sLiteClient) (*ProxyServer, error) {
	u, err := url.Parse(cfg.UpstreamURL)
	if err != nil {
		return nil, fmt.Errorf("invalid UPSTREAM_URL: %w", err)
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	origDirector := rp.Director
	rp.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = u.Host
	}
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("[proxy] upstream error %s %s: %v", r.Method, r.URL.Path, err)
		writeJSONError(w, http.StatusBadGateway, "upstream sandbox-manager error: "+err.Error())
	}

	return &ProxyServer{
		cfg:      cfg,
		backend:  backend,
		store:    store,
		k8s:      k8s,
		upstream: u,
		revProxy: rp,
		httpCli: &http.Client{
			Timeout: 60 * time.Second,
		},
		envdCli: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: cfg.EnvdInsecureTLS},
			},
		},
	}, nil
}

func (p *ProxyServer) newEnvdRequest(ctx context.Context, method, sandboxID, domain, path string, body io.Reader) (*http.Request, error) {
	if domain == "" {
		domain = p.cfg.E2BDomain
	}
	if p.envdBaseURLFunc != nil {
		return http.NewRequestWithContext(ctx, method, p.envdBaseURLFunc(sandboxID, domain)+path, body)
	}
	if p.cfg.DataGatewayURL != "" {
		req, err := http.NewRequestWithContext(ctx, method, p.cfg.DataGatewayURL+path, body)
		if err != nil {
			return nil, err
		}
		req.Host = fmt.Sprintf("49983-%s.%s", sandboxID, domain)
		return req, nil
	}
	return http.NewRequestWithContext(ctx, method, fmt.Sprintf("%s://49983-%s.%s%s", p.cfg.EnvdScheme, sandboxID, domain, path), body)
}

func (p *ProxyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}

	// 1. Health check
	if r.Method == http.MethodGet && path == "/healthz" {
		running, paused, snaps := p.store.Stats()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"backend":   p.backend.Name(),
			"pvName":    p.backend.PVName(),
			"upstream":  p.cfg.UpstreamURL,
			"sandboxes": map[string]int{"running": running, "paused": paused},
			"snapshots": snaps,
		})
		return
	}

	// 2. Create sandbox (v1 & v2) -> handles snapshot fork & auto CSI mount
	if r.Method == http.MethodPost && (path == "/sandboxes" || path == "/v2/sandboxes") {
		p.handleCreateSandbox(w, r)
		return
	}

	// 3. Snapshots collection: GET /snapshots
	if r.Method == http.MethodGet && path == "/snapshots" {
		p.handleListSnapshots(w, r)
		return
	}

	// 4. Snapshot delete: DELETE /snapshots/{snapshotID}
	if r.Method == http.MethodDelete && strings.HasPrefix(path, "/snapshots/") {
		snapID := strings.TrimPrefix(path, "/snapshots/")
		if snapID != "" && !strings.Contains(snapID, "/") {
			p.handleDeleteSnapshot(w, r, snapID)
			return
		}
	}

	// 5. Templates endpoints
	if path == "/templates" && r.Method == http.MethodGet {
		p.handleListTemplates(w, r)
		return
	}
	if strings.HasPrefix(path, "/templates/") {
		tplID := strings.TrimPrefix(path, "/templates/")
		if tplID != "" && !strings.Contains(tplID, "/") {
			if r.Method == http.MethodGet {
				p.handleGetTemplate(w, r, tplID)
				return
			}
			if r.Method == http.MethodDelete {
				if _, ok := p.store.ResolveSnapshot(tplID); ok {
					p.handleDeleteSnapshot(w, r, tplID)
					return
				}
			}
		}
	}

	// 6. Batch metrics: GET /sandboxes/metrics
	if r.Method == http.MethodGet && path == "/sandboxes/metrics" {
		p.handleBatchMetrics(w, r)
		return
	}

	// 7. Per-sandbox routes: /sandboxes/{id}/... or /v2/sandboxes/{id}/...
	if sbxID, rest, ok := parseSandboxRoute(path); ok {
		switch {
		case r.Method == http.MethodPost && (rest == "/snapshots" || rest == "/snapshot"):
			p.handleCreateSnapshot(w, r, sbxID)
			return
		case r.Method == http.MethodGet && rest == "/metrics":
			p.handleSandboxMetrics(w, r, sbxID)
			return
		case r.Method == http.MethodGet && rest == "/logs":
			p.handleSandboxLogs(w, r, sbxID)
			return
		case r.Method == http.MethodDelete && rest == "":
			p.handleDeleteSandbox(w, r, sbxID)
			return
		case strings.HasPrefix(path, "/v2/") && (rest == "/connect" || rest == "/pause" || rest == "/resume" || rest == "/timeout"):
			// Normalize E2B SDK v2 lifecycle paths to OpenKruise v1 paths
			r.URL.Path = "/sandboxes/" + sbxID + rest
		}
	}

	// 8. All other routes (GET /v2/sandboxes, GET /sandboxes/{id}, timeout, pause, resume, connect) -> passthrough
	p.revProxy.ServeHTTP(w, r)
}

func parseSandboxRoute(path string) (sandboxID, rest string, ok bool) {
	var trimmed string
	switch {
	case strings.HasPrefix(path, "/v2/sandboxes/"):
		trimmed = strings.TrimPrefix(path, "/v2/sandboxes/")
	case strings.HasPrefix(path, "/sandboxes/"):
		trimmed = strings.TrimPrefix(path, "/sandboxes/")
	default:
		return "", "", false
	}
	if trimmed == "" || trimmed == "metrics" {
		return "", "", false
	}
	idx := strings.IndexByte(trimmed, '/')
	if idx < 0 {
		return trimmed, "", true
	}
	return trimmed[:idx], trimmed[idx:], true
}

func (p *ProxyServer) shouldAutoMount(templateID string) bool {
	pat := strings.TrimSpace(p.cfg.AutoMountPattern)
	if pat == "" || pat == "none" {
		return false
	}
	if pat == "*" {
		return true
	}
	for _, token := range strings.Split(pat, ",") {
		t := strings.TrimSpace(token)
		if t != "" && strings.Contains(templateID, t) {
			return true
		}
	}
	return false
}

func (p *ProxyServer) handleCreateSandbox(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var reqMap map[string]any
	if err := json.Unmarshal(rawBody, &reqMap); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}

	tplID, _ := reqMap["templateID"].(string)
	tplID = strings.TrimSpace(tplID)
	if tplID == "" {
		writeJSONError(w, http.StatusBadRequest, "templateID is required")
		return
	}

	meta := toStringMap(reqMap["metadata"])
	envVars := toStringMap(reqMap["envVars"])
	timeout := 300
	if t, ok := reqMap["timeout"].(float64); ok && t > 0 {
		timeout = int(t)
	}

	// Parse any existing user-specified CSI mounts
	var mounts []CsiVolumeMount
	if rawCSI := meta[csiConfigMetaKey]; rawCSI != "" {
		if err := json.Unmarshal([]byte(rawCSI), &mounts); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid csi-volume-config JSON: "+err.Error())
			return
		}
	}

	var (
		runID            = "run-" + shortRandID(6)
		workspaceSubPath string
		actualTemplate   = tplID
		fromSnapshotID   string
	)

	// Case A: Creating / Forking from a Snapshot!
	if snap, ok := p.store.ResolveSnapshot(tplID); ok {
		if !p.backend.SnapshotExists(snap.SnapshotID) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("snapshot %s storage data not found", snap.SnapshotID))
			return
		}
		clonedSub, err := p.backend.CloneFromSnapshot(r.Context(), snap.SnapshotID, runID)
		if err != nil {
			log.Printf("[snapshot] clone %s -> %s failed: %v", snap.SnapshotID, runID, err)
			writeJSONError(w, http.StatusInternalServerError, "failed to clone snapshot: "+err.Error())
			return
		}
		actualTemplate = snap.SourceTemplateID
		workspaceSubPath = clonedSub
		fromSnapshotID = snap.SnapshotID
		reqMap["templateID"] = actualTemplate

		// Replace or prepend /workspace mount with cloned snapshot directory; keep user's other mounts (e.g. /mnt/shared)
		mounts = upsertWorkspaceMount(mounts, CsiVolumeMount{
			PVName:    p.backend.PVName(),
			SubPath:   clonedSub,
			MountPath: "/workspace",
			ReadOnly:  false,
		})
		csiJSON, _ := json.Marshal(mounts)
		meta[csiConfigMetaKey] = string(csiJSON)
		meta["e2b.snapshot.source"] = snap.SnapshotID
		reqMap["metadata"] = meta
	} else {
		// Case B: Normal create
		if existingSub := findWorkspaceSubPath(mounts, false); existingSub != "" {
			workspaceSubPath = existingSub
		} else if p.shouldAutoMount(actualTemplate) {
			sub, err := p.backend.EnsureRunDir(r.Context(), runID)
			if err != nil {
				log.Printf("[create] ensure run dir %s failed: %v", runID, err)
				writeJSONError(w, http.StatusInternalServerError, "failed to prepare workspace directory: "+err.Error())
				return
			}
			workspaceSubPath = sub
			mounts = upsertWorkspaceMount(mounts, CsiVolumeMount{
				PVName:    p.backend.PVName(),
				SubPath:   sub,
				MountPath: "/workspace",
				ReadOnly:  false,
			})
			csiJSON, _ := json.Marshal(mounts)
			meta[csiConfigMetaKey] = string(csiJSON)
			reqMap["metadata"] = meta
		}
	}

	// Forward to upstream OpenKruise sandbox-manager (`POST /sandboxes`)
	fwdBody, _ := json.Marshal(reqMap)
	upResp, upBytes, err := p.callUpstream(r.Context(), http.MethodPost, "/sandboxes", r.Header, fwdBody)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream create sandbox failed: "+err.Error())
		return
	}

	if upResp.StatusCode == http.StatusOK || upResp.StatusCode == http.StatusCreated {
		var sbxInfo map[string]any
		if json.Unmarshal(upBytes, &sbxInfo) == nil {
			sbxID, _ := sbxInfo["sandboxID"].(string)
			tok, _ := sbxInfo["envdAccessToken"].(string)
			dom, _ := sbxInfo["domain"].(string)
			if sbxID != "" {
				rec := &SandboxRecord{
					SandboxID:        sbxID,
					BackendSandboxID: sbxID,
					TemplateID:       actualTemplate,
					RunID:            runID,
					WorkspaceSubPath: workspaceSubPath,
					CSIMounts:        mounts,
					EnvVars:          envVars,
					Metadata:         meta,
					EnvdAccessToken:  tok,
					Domain:           dom,
					State:            "running",
					Timeout:          timeout,
					CreatedAt:        time.Now().UTC(),
					LastRawInfo:      upBytes,
				}
				if err := p.store.PutSandbox(rec); err != nil {
					log.Printf("[store] persist sandbox %s warning: %v", sbxID, err)
				}
				if fromSnapshotID != "" {
					log.Printf("[snapshot] forked sandbox %s from snapshot %s (template=%s, subPath=%s)", sbxID, fromSnapshotID, actualTemplate, workspaceSubPath)
				}
			}
		}
	}

	copyUpstreamResponse(w, upResp, upBytes)
}

func (p *ProxyServer) handleCreateSnapshot(w http.ResponseWriter, r *http.Request, sandboxID string) {
	// Verify API key against upstream via GET /sandboxes/{id} so unauthorized callers cannot snapshot
	upResp, upBytes, err := p.callUpstream(r.Context(), http.MethodGet, "/sandboxes/"+url.PathEscape(sandboxID), r.Header, nil)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream lookup failed: "+err.Error())
		return
	}
	if upResp.StatusCode != http.StatusOK {
		copyUpstreamResponse(w, upResp, upBytes)
		return
	}

	var req struct {
		Name            string `json:"name"`
		Memory          bool   `json:"memory"`
		Mode            string `json:"mode"` // "filesystem" | "full"
		SkipIfUnchanged bool   `json:"skipIfUnchanged"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}

	// Resolve source sandbox info from store or upstream metadata
	rec, ok := p.store.GetSandbox(sandboxID)
	if !ok || rec.WorkspaceSubPath == "" {
		rec = p.recoverRecordFromUpstream(sandboxID, upBytes, rec)
	}
	if rec == nil || rec.WorkspaceSubPath == "" {
		writeJSONError(w, http.StatusBadRequest, "sandbox has no persistent workspace mounted (use a CSI-enabled template such as dev-python-jfs)")
		return
	}

	if req.SkipIfUnchanged && rec.LastSnapshotID != "" && p.backend.SnapshotExists(rec.LastSnapshotID) {
		if existing, exists := p.store.ResolveSnapshot(rec.LastSnapshotID); exists {
			writeJSON(w, http.StatusCreated, map[string]any{
				"snapshotID": existing.SnapshotID,
				"names":      existing.Names,
			})
			return
		}
	}

	// Best-effort guest `sync` to flush page cache to JuiceFS before CoW clone
	if p.cfg.EnableGuestSync && rec.EnvdAccessToken != "" {
		p.bestEffortGuestSync(r.Context(), rec.SandboxID, rec.Domain, rec.EnvdAccessToken)
	}

	snapID := "snap_" + shortRandID(6)
	snapSubPath, err := p.backend.CreateSnapshot(r.Context(), rec.WorkspaceSubPath, snapID)
	if err != nil {
		log.Printf("[snapshot] create snapshot for %s (subPath=%s) failed: %v", sandboxID, rec.WorkspaceSubPath, err)
		writeJSONError(w, http.StatusInternalServerError, "snapshot creation failed: "+err.Error())
		return
	}

	names := []string{}
	if n := strings.TrimSpace(req.Name); n != "" {
		names = append(names, n)
	}
	snapRec := &SnapshotRecord{
		SnapshotID:       snapID,
		Names:            names,
		SourceSandboxID:  sandboxID,
		SourceTemplateID: rec.TemplateID,
		SnapshotSubPath:  snapSubPath,
		Memory:           false, // JuiceFS backend is filesystem-level CoW
		Metadata:         rec.Metadata,
		CreatedAt:        time.Now().UTC(),
	}
	if err := p.store.PutSnapshot(snapRec); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save snapshot metadata: "+err.Error())
		return
	}
	rec.LastSnapshotID = snapID
	_ = p.store.PutSandbox(rec)

	log.Printf("[snapshot] created %s from sandbox %s (subPath=%s -> %s, names=%v)", snapID, sandboxID, rec.WorkspaceSubPath, snapSubPath, names)
	writeJSON(w, http.StatusCreated, map[string]any{
		"snapshotID": snapRec.SnapshotID,
		"names":      snapRec.Names,
	})
}

func (p *ProxyServer) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
	if !p.verifyAPIKeyPresent(w, r) {
		return
	}
	q := r.URL.Query()
	sbxID := q.Get("sandboxID")
	if sbxID == "" {
		sbxID = q.Get("sandboxId")
	}
	name := q.Get("name")
	limit := 100
	if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 && l <= 1000 {
		limit = l
	}
	offset := 0
	if nt := q.Get("nextToken"); nt != "" {
		if o, err := strconv.Atoi(nt); err == nil && o >= 0 {
			offset = o
		}
	}

	all := p.store.ListSnapshots(sbxID, name)
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	if end < len(all) {
		w.Header().Set("X-Next-Token", strconv.Itoa(end))
	}

	out := make([]map[string]any, 0, end-offset)
	for _, s := range all[offset:end] {
		names := s.Names
		if names == nil {
			names = []string{}
		}
		out = append(out, map[string]any{
			"snapshotID":       s.SnapshotID,
			"names":            names,
			"sourceSandboxID":  s.SourceSandboxID,
			"sourceTemplateID": s.SourceTemplateID,
			"createdAt":        s.CreatedAt.Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *ProxyServer) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request, idOrName string) {
	if !p.verifyAPIKeyPresent(w, r) {
		return
	}
	snap, err := p.store.DeleteSnapshot(idOrName)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to delete snapshot metadata: "+err.Error())
		return
	}
	if snap == nil {
		writeJSONError(w, http.StatusNotFound, "snapshot not found: "+idOrName)
		return
	}
	if err := p.backend.DeleteSnapshot(r.Context(), snap.SnapshotID); err != nil {
		log.Printf("[snapshot] delete storage data for %s warning: %v", snap.SnapshotID, err)
	}
	log.Printf("[snapshot] deleted %s", snap.SnapshotID)
	w.WriteHeader(http.StatusNoContent)
}

func (p *ProxyServer) handleDeleteSandbox(w http.ResponseWriter, r *http.Request, sandboxID string) {
	upResp, upBytes, err := p.callUpstream(r.Context(), http.MethodDelete, "/sandboxes/"+url.PathEscape(sandboxID), r.Header, nil)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream delete failed: "+err.Error())
		return
	}
	if upResp.StatusCode == http.StatusNoContent || upResp.StatusCode == http.StatusOK || upResp.StatusCode == http.StatusNotFound {
		_ = p.store.DeleteSandbox(sandboxID)
	}
	copyUpstreamResponse(w, upResp, upBytes)
}

func (p *ProxyServer) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	if !p.verifyAPIKeyPresent(w, r) {
		return
	}
	if p.k8s != nil {
		if tpls, err := p.k8s.ListTemplates(r.Context()); err == nil {
			writeJSON(w, http.StatusOK, tpls)
			return
		} else {
			log.Printf("[k8s] list templates fallback: %v", err)
		}
	}
	p.revProxy.ServeHTTP(w, r)
}

func (p *ProxyServer) handleGetTemplate(w http.ResponseWriter, r *http.Request, tplID string) {
	if !p.verifyAPIKeyPresent(w, r) {
		return
	}
	if p.k8s != nil {
		if tpls, err := p.k8s.ListTemplates(r.Context()); err == nil {
			for _, t := range tpls {
				if t.TemplateID == tplID {
					writeJSON(w, http.StatusOK, t)
					return
				}
			}
			writeJSONError(w, http.StatusNotFound, "template not found: "+tplID)
			return
		}
	}
	p.revProxy.ServeHTTP(w, r)
}

func (p *ProxyServer) handleSandboxMetrics(w http.ResponseWriter, r *http.Request, sandboxID string) {
	upResp, upBytes, err := p.callUpstream(r.Context(), http.MethodGet, "/sandboxes/"+url.PathEscape(sandboxID), r.Header, nil)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream lookup failed: "+err.Error())
		return
	}
	if upResp.StatusCode != http.StatusOK {
		copyUpstreamResponse(w, upResp, upBytes)
		return
	}
	metric, err := p.fetchSingleSandboxMetric(r.Context(), sandboxID, upBytes)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "failed to fetch envd metrics: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, []map[string]any{metric})
}

func (p *ProxyServer) handleBatchMetrics(w http.ResponseWriter, r *http.Request) {
	if !p.verifyAPIKeyPresent(w, r) {
		return
	}
	idsParam := strings.TrimSpace(r.URL.Query().Get("sandbox_ids"))
	if idsParam == "" {
		writeJSON(w, http.StatusOK, map[string]any{"sandboxes": map[string]any{}})
		return
	}
	out := make(map[string]any)
	for _, rawID := range strings.Split(idsParam, ",") {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		upResp, upBytes, err := p.callUpstream(r.Context(), http.MethodGet, "/sandboxes/"+url.PathEscape(id), r.Header, nil)
		if err != nil || upResp.StatusCode != http.StatusOK {
			continue
		}
		if m, err := p.fetchSingleSandboxMetric(r.Context(), id, upBytes); err == nil {
			out[id] = m
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sandboxes": out})
}

func (p *ProxyServer) fetchSingleSandboxMetric(ctx context.Context, sandboxID string, upstreamInfo []byte) (map[string]any, error) {
	var info map[string]any
	_ = json.Unmarshal(upstreamInfo, &info)
	token, _ := info["envdAccessToken"].(string)
	domain, _ := info["domain"].(string)
	if token == "" {
		if rec, ok := p.store.GetSandbox(sandboxID); ok {
			token = rec.EnvdAccessToken
			if domain == "" {
				domain = rec.Domain
			}
		}
	}
	req, err := p.newEnvdRequest(ctx, http.MethodGet, sandboxID, domain, "/metrics", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("X-Access-Token", token)
	}
	resp, err := p.envdCli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("envd metrics http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	memUsed := numOr(raw["mem_used"], mibToBytes(raw["mem_used_mib"], 0))
	memTotal := numOr(raw["mem_total"], mibToBytes(raw["mem_total_mib"], 0))
	return map[string]any{
		"timestamp":     now.Format(time.RFC3339),
		"timestampUnix": now.Unix(),
		"cpuCount":      numOr(raw["cpu_count"], numOr(info["cpuCount"], 1)),
		"cpuUsedPct":    numOr(raw["cpu_used_pct"], 0),
		"memUsed":       memUsed,
		"memTotal":      memTotal,
		"diskUsed":      numOr(raw["disk_used"], 0),
		"diskTotal":     numOr(raw["disk_total"], 0),
	}, nil
}

func (p *ProxyServer) handleSandboxLogs(w http.ResponseWriter, r *http.Request, sandboxID string) {
	if !p.verifyAPIKeyPresent(w, r) {
		return
	}
	if p.k8s == nil {
		writeJSONError(w, http.StatusNotImplemented, "k8s in-cluster logs client unavailable")
		return
	}
	limit := 200
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l <= 2000 {
		limit = l
	}
	text, err := p.k8s.GetSandboxLogs(r.Context(), sandboxID, limit)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	logs := make([]map[string]any, 0, len(lines))
	now := time.Now().UTC().Format(time.RFC3339)
	for _, ln := range lines {
		if ln == "" {
			continue
		}
		logs = append(logs, map[string]any{
			"timestamp": now,
			"line":      ln,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (p *ProxyServer) bestEffortGuestSync(ctx context.Context, sandboxID, domain, token string) {
	syncCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]any{
		"process": map[string]any{
			"cmd":  "/bin/sh",
			"args": []string{"-c", "sync"},
			"cwd":  "/workspace",
		},
	})
	frame := make([]byte, 5+len(payload))
	frame[0] = 0
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)

	req, err := p.newEnvdRequest(syncCtx, http.MethodPost, sandboxID, domain, "/process.Process/Start", bytes.NewReader(frame))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("X-Access-Token", token)
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("user:")))

	resp, err := p.envdCli.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

func (p *ProxyServer) recoverRecordFromUpstream(sandboxID string, upBytes []byte, existing *SandboxRecord) *SandboxRecord {
	var info map[string]any
	if err := json.Unmarshal(upBytes, &info); err != nil {
		return existing
	}
	meta := toStringMap(info["metadata"])
	var mounts []CsiVolumeMount
	if rawCSI := meta[csiConfigMetaKey]; rawCSI != "" {
		_ = json.Unmarshal([]byte(rawCSI), &mounts)
	}
	sub := findWorkspaceSubPath(mounts, true)
	tpl, _ := info["templateID"].(string)
	tok, _ := info["envdAccessToken"].(string)
	dom, _ := info["domain"].(string)
	rec := &SandboxRecord{
		SandboxID:        sandboxID,
		BackendSandboxID: sandboxID,
		TemplateID:       tpl,
		WorkspaceSubPath: sub,
		CSIMounts:        mounts,
		Metadata:         meta,
		EnvdAccessToken:  tok,
		Domain:           dom,
		State:            "running",
		CreatedAt:        time.Now().UTC(),
		LastRawInfo:      upBytes,
	}
	if existing != nil && existing.LastSnapshotID != "" {
		rec.LastSnapshotID = existing.LastSnapshotID
	}
	return rec
}

func (p *ProxyServer) callUpstream(ctx context.Context, method, path string, inHeader http.Header, body []byte) (*http.Response, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.cfg.UpstreamURL+path, reader)
	if err != nil {
		return nil, nil, err
	}
	for _, k := range []string{"X-API-Key", "Authorization", "Accept"} {
		if v := inHeader.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.httpCli.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp, data, err
}

func (p *ProxyServer) verifyAPIKeyPresent(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("X-API-Key")) == "" && strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		writeJSONError(w, http.StatusUnauthorized, "X-API-Key header is required")
		return false
	}
	return true
}

func copyUpstreamResponse(w http.ResponseWriter, resp *http.Response, body []byte) {
	for k, vals := range resp.Header {
		if strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if len(body) > 0 {
		_, _ = w.Write(body)
	}
}

func findWorkspaceSubPath(mounts []CsiVolumeMount, fallbackFirst bool) string {
	for _, m := range mounts {
		if filepath.Clean(m.MountPath) == "/workspace" && m.SubPath != "" {
			return m.SubPath
		}
	}
	if fallbackFirst {
		for _, m := range mounts {
			if !m.ReadOnly && m.SubPath != "" {
				return m.SubPath
			}
		}
	}
	return ""
}

func upsertWorkspaceMount(mounts []CsiVolumeMount, ws CsiVolumeMount) []CsiVolumeMount {
	out := make([]CsiVolumeMount, 0, len(mounts)+1)
	replaced := false
	for _, m := range mounts {
		if filepath.Clean(m.MountPath) == "/workspace" {
			out = append(out, ws)
			replaced = true
		} else {
			out = append(out, m)
		}
	}
	if !replaced {
		out = append([]CsiVolumeMount{ws}, out...)
	}
	return out
}

func toStringMap(v any) map[string]string {
	out := make(map[string]string)
	m, ok := v.(map[string]any)
	if !ok {
		return out
	}
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		} else if val != nil {
			b, _ := json.Marshal(val)
			out[k] = string(b)
		}
	}
	return out
}

func numOr(v any, def any) any {
	if v == nil {
		return def
	}
	return v
}

func mibToBytes(v any, def int64) int64 {
	if f, ok := v.(float64); ok && f > 0 {
		return int64(f * 1024 * 1024)
	}
	return def
}

func shortRandID(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"code": status, "message": msg})
}

func main() {
	cfg := loadConfig()
	backend, err := NewJuiceFSBackend(cfg.JuiceFSRoot, cfg.PVName, cfg.JuiceFSBin, cfg.CloneMode)
	if err != nil {
		log.Fatalf("init backend failed: %v", err)
	}
	store, err := NewStateStore(filepath.Join(cfg.JuiceFSRoot, ".e2b-proxy", "state.json"))
	if err != nil {
		log.Fatalf("init state store failed: %v", err)
	}
	k8s := NewInClusterK8sClient(cfg.Namespace)
	srv, err := NewProxyServer(cfg, backend, store, k8s)
	if err != nil {
		log.Fatalf("init proxy server failed: %v", err)
	}

	log.Printf("[e2b-snapshot-proxy] listening on %s | upstream=%s | backend=%s(root=%s, pv=%s, mode=%s) | autoMount=%s",
		cfg.ListenAddr, cfg.UpstreamURL, backend.Name(), cfg.JuiceFSRoot, cfg.PVName, cfg.CloneMode, cfg.AutoMountPattern)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
	}
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
