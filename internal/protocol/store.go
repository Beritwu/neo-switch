package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// TraceStore persists redacted turn records under a local directory. Records
// contain only metadata and digests; prompts, tool arguments, raw tool IDs and
// raw answers are never written.
type TraceStore struct {
	Dir string

	mu     sync.Mutex
	latest map[string]time.Time
}

var traceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ValidTraceID reports whether id is a safe local trace identifier.
func ValidTraceID(id string) bool {
	return traceIDPattern.MatchString(id)
}

// NewTraceStore creates a store rooted at dir. An empty dir disables
// persistence.
func NewTraceStore(dir string) *TraceStore {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	return &TraceStore{Dir: dir}
}

// TraceDir resolves the configured trace directory: explicit value, then
// NEOSWITCH_TRACE_DIR, then base (the daemon state directory) + "traces".
func TraceDir(explicit, base string) string {
	if dir := strings.TrimSpace(explicit); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv(TraceDirEnv)); dir != "" {
		return dir
	}
	if strings.TrimSpace(base) != "" {
		return filepath.Join(base, "traces")
	}
	return ""
}

func (s *TraceStore) path(id string) (string, error) {
	if s == nil || s.Dir == "" {
		return "", errors.New("trace store is not configured")
	}
	if !ValidTraceID(id) {
		return "", fmt.Errorf("invalid trace id %q", id)
	}
	return filepath.Join(s.Dir, id+".json"), nil
}

// Save writes the record atomically with owner-only permissions on POSIX.
func (s *TraceStore) Save(rec Record) error {
	if s == nil {
		return nil
	}
	if !ValidTraceID(rec.TurnID) {
		return fmt.Errorf("invalid trace id %q", rec.TurnID)
	}
	updated, updatedErr := time.Parse(time.RFC3339Nano, rec.UpdatedAt)
	s.mu.Lock()
	defer s.mu.Unlock()
	if updatedErr == nil && s.latest != nil {
		if prev, ok := s.latest[rec.TurnID]; ok && updated.Before(prev) {
			// A slower goroutine is persisting an older snapshot (for example
			// before a provider released its budget); keep the newer record.
			return nil
		}
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	target, err := s.path(rec.TurnID)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, ".trace-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil && !os.IsPermission(err) {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	if updatedErr == nil {
		if s.latest == nil {
			s.latest = map[string]time.Time{}
		}
		s.latest[rec.TurnID] = updated
	}
	return nil
}

// Load reads one redacted record by local trace ID.
func (s *TraceStore) Load(id string) (Record, error) {
	if s == nil {
		return Record{}, errors.New("trace store is not configured")
	}
	path, err := s.path(id)
	if err != nil {
		return Record{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Record{}, err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Prune removes records older than maxAge (0 disables pruning).
func (s *TraceStore) Prune(now time.Time, maxAge time.Duration) {
	if s == nil || maxAge <= 0 {
		return
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > maxAge {
			_ = os.Remove(filepath.Join(s.Dir, entry.Name()))
		}
	}
}
