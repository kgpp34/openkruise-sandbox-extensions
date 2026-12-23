package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type CsiVolumeMount struct {
	PVName    string `json:"pvName"`
	SubPath   string `json:"subPath,omitempty"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly"`
}

type SandboxRecord struct {
	SandboxID        string            `json:"sandboxID"`        // External logical ID (stable across pause/resume)
	BackendSandboxID string            `json:"backendSandboxID"` // Current upstream sandbox-manager sandboxID
	TemplateID       string            `json:"templateID"`
	RunID            string            `json:"runID"`
	WorkspaceSubPath string            `json:"workspaceSubPath"`
	CSIMounts        []CsiVolumeMount  `json:"csiMounts,omitempty"`
	EnvVars          map[string]string `json:"envVars,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	EnvdAccessToken  string            `json:"envdAccessToken,omitempty"`
	Domain           string            `json:"domain,omitempty"`
	State            string            `json:"state"` // running | paused
	Timeout          int               `json:"timeout"`
	CreatedAt        time.Time         `json:"createdAt"`
	PausedAt         *time.Time        `json:"pausedAt,omitempty"`
	LastSnapshotID   string            `json:"lastSnapshotID,omitempty"`
	LastRawInfo      json.RawMessage   `json:"lastRawInfo,omitempty"`
}

type SnapshotRecord struct {
	SnapshotID       string            `json:"snapshotID"`
	Names            []string          `json:"names"`
	SourceSandboxID  string            `json:"sourceSandboxID"`
	SourceTemplateID string            `json:"sourceTemplateID"`
	SnapshotSubPath  string            `json:"snapshotSubPath"`
	Memory           bool              `json:"memory"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	CreatedAt        time.Time         `json:"createdAt"`
}

type persistedState struct {
	Sandboxes map[string]*SandboxRecord  `json:"sandboxes"`
	Snapshots map[string]*SnapshotRecord `json:"snapshots"`
	NameIndex map[string]string          `json:"nameIndex"` // snapshot name -> snapshotID
}

type StateStore struct {
	mu       sync.RWMutex
	filePath string
	state    persistedState
}

func NewStateStore(filePath string) (*StateStore, error) {
	s := &StateStore{
		filePath: filePath,
		state: persistedState{
			Sandboxes: make(map[string]*SandboxRecord),
			Snapshots: make(map[string]*SnapshotRecord),
			NameIndex: make(map[string]string),
		},
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return nil, err
	}
	if raw, err := os.ReadFile(filePath); err == nil && len(raw) > 0 {
		var loaded persistedState
		if err := json.Unmarshal(raw, &loaded); err == nil {
			if loaded.Sandboxes == nil {
				loaded.Sandboxes = make(map[string]*SandboxRecord)
			}
			if loaded.Snapshots == nil {
				loaded.Snapshots = make(map[string]*SnapshotRecord)
			}
			if loaded.NameIndex == nil {
				loaded.NameIndex = make(map[string]string)
			}
			s.state = loaded
		}
	}
	return s, nil
}

func (s *StateStore) persistLocked() error {
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.filePath)
}

func (s *StateStore) PutSandbox(rec *SandboxRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	s.state.Sandboxes[rec.SandboxID] = &cp
	return s.persistLocked()
}

func (s *StateStore) GetSandbox(id string) (*SandboxRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.state.Sandboxes[id]
	if !ok {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

func (s *StateStore) DeleteSandbox(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state.Sandboxes, id)
	return s.persistLocked()
}

func (s *StateStore) ListPausedSandboxes() []*SandboxRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*SandboxRecord
	for _, r := range s.state.Sandboxes {
		if r.State == "paused" {
			cp := *r
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (s *StateStore) PutSnapshot(snap *SnapshotRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *snap
	s.state.Snapshots[snap.SnapshotID] = &cp
	for _, n := range snap.Names {
		if n != "" {
			s.state.NameIndex[n] = snap.SnapshotID
		}
	}
	return s.persistLocked()
}

func (s *StateStore) ResolveSnapshot(idOrName string) (*SnapshotRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if snap, ok := s.state.Snapshots[idOrName]; ok {
		cp := *snap
		return &cp, true
	}
	if mappedID, ok := s.state.NameIndex[idOrName]; ok {
		if snap, ok2 := s.state.Snapshots[mappedID]; ok2 {
			cp := *snap
			return &cp, true
		}
	}
	return nil, false
}

func (s *StateStore) DeleteSnapshot(idOrName string) (*SnapshotRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	targetID := idOrName
	if _, ok := s.state.Snapshots[targetID]; !ok {
		if mapped, ok2 := s.state.NameIndex[idOrName]; ok2 {
			targetID = mapped
		}
	}
	snap, ok := s.state.Snapshots[targetID]
	if !ok {
		return nil, nil
	}
	delete(s.state.Snapshots, targetID)
	for k, v := range s.state.NameIndex {
		if v == targetID {
			delete(s.state.NameIndex, k)
		}
	}
	cp := *snap
	return &cp, s.persistLocked()
}

func (s *StateStore) ListSnapshots(sandboxID, name string) []*SnapshotRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*SnapshotRecord
	for _, snap := range s.state.Snapshots {
		if sandboxID != "" && snap.SourceSandboxID != sandboxID {
			continue
		}
		if name != "" {
			matched := false
			for _, n := range snap.Names {
				if n == name {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		cp := *snap
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (s *StateStore) Stats() (running, paused, snapshots int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.state.Sandboxes {
		if r.State == "paused" {
			paused++
		} else {
			running++
		}
	}
	snapshots = len(s.state.Snapshots)
	return
}
