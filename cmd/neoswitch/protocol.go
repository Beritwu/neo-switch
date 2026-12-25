package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/yldm-ai/neo-switch/internal/daemon"
	"github.com/yldm-ai/neo-switch/internal/protocol"
	"github.com/yldm-ai/neo-switch/internal/server"
)

// configuredTraceDir resolves the trace directory used by the CLI and
// in-process proxies: NEOSWITCH_TRACE_DIR, else <daemon state dir>/traces.
func configuredTraceDir() string {
	base := ""
	if dir, err := daemon.Dir(); err == nil {
		base = dir
	}
	return protocol.TraceDir("", base)
}

// traceCommand shows redacted turn records. Records contain only metadata and
// digests; prompts, tool arguments and raw answers are never persisted.
func traceCommand(args []string, out io.Writer) error {
	dir := configuredTraceDir()
	if dir == "" {
		return fmt.Errorf("trace directory is not configured; set NEOSWITCH_TRACE_DIR or run the daemon")
	}
	store := protocol.NewTraceStore(dir)
	if len(args) == 0 || (len(args) == 1 && args[0] == "list") {
		return listTraces(dir, out)
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: neoswitch trace [turn-id|list]")
	}
	id := strings.TrimSpace(args[0])
	rec, err := store.Load(id)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("trace %q is unavailable (evidence missing): %w", id, err)
		}
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(rec)
}

type traceListEntry struct {
	TurnID    string        `json:"turn_id"`
	Mode      protocol.Mode `json:"mode"`
	Purpose   string        `json:"purpose,omitempty"`
	UpdatedAt string        `json:"updated_at,omitempty"`
	Attempts  int           `json:"attempts"`
	Segments  int           `json:"segments"`
	Actions   int           `json:"actions"`
}

func listTraces(dir string, out io.Writer) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintln(out, "no turn records yet")
			return nil
		}
		return err
	}
	type item struct {
		at traceListEntry
		ts time.Time
	}
	var items []item
	store := protocol.NewTraceStore(dir)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !protocol.ValidTraceID(id) {
			continue
		}
		rec, err := store.Load(id)
		if err != nil {
			continue
		}
		ts, _ := time.Parse(time.RFC3339Nano, rec.UpdatedAt)
		items = append(items, item{
			at: traceListEntry{
				TurnID:    rec.TurnID,
				Mode:      rec.Mode,
				Purpose:   rec.Purpose,
				UpdatedAt: rec.UpdatedAt,
				Attempts:  len(rec.Attempts),
				Segments:  len(rec.Segments),
				Actions:   len(rec.Actions),
			},
			ts: ts,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ts.After(items[j].ts) })
	if len(items) == 0 {
		fmt.Fprintln(out, "no turn records yet")
		return nil
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	rows := make([]traceListEntry, 0, len(items))
	for _, it := range items {
		rows = append(rows, it.at)
	}
	return enc.Encode(rows)
}

// capabilitiesCommand prints the request-constraint capability table for the
// configured backend path.
func capabilitiesCommand() error {
	backend, model, backendName, err := configuredBackend(context.Background())
	if err != nil {
		return err
	}
	table := server.CapabilityTable(backend)
	type row struct {
		Name  string                `json:"name"`
		Level protocol.SupportLevel `json:"level"`
		Note  string                `json:"note,omitempty"`
	}
	rows := make([]row, 0, len(protocol.ConstraintNames()))
	for _, name := range protocol.ConstraintNames() {
		capability, ok := table[name]
		if !ok {
			capability = protocol.Capability{Level: protocol.SupportUnsupported, Note: "capability is not declared for this backend"}
		}
		rows = append(rows, row{Name: name, Level: capability.Level, Note: capability.Note})
	}
	output := struct {
		Backend      string                   `json:"backend"`
		Model        string                   `json:"model"`
		PolicyRev    string                   `json:"policy_rev"`
		Capabilities []row                    `json:"capabilities"`
		Table        protocol.CapabilityTable `json:"table"`
	}{
		Backend:      backendName,
		Model:        model,
		PolicyRev:    protocol.PolicyRev,
		Capabilities: rows,
		Table:        table,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(output)
}
