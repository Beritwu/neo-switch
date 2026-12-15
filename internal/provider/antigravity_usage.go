package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode"

	"github.com/yldm-ai/neo-switch/internal/daemon"
)

const (
	// agyAccountMinVersion is the first agy release that added `agy login --status`.
	// Older agy releases treat unknown positional arguments as prompts or interactive starts.
	agyAccountMinVersion = "1.5.28"
	// maxAccountOutputBytes caps stdout read from `agy login --status` and `agy --version`.
	maxAccountOutputBytes = 8192
)

// ErrAccountStatusUnsupported means the installed agy predates `agy login --status` (1.5.28).
var ErrAccountStatusUnsupported = errors.New("agy login --status requires agy 1.5.28 or later")

// AccountInfo is the signed-in account reported by `agy login --status`.
type AccountInfo struct {
	Account    string
	AuthMethod string
}

// UsageReport is the structured payload returned by `agy -p /usage --output-format json`.
// agy 1.1.11+ answers read-only slash commands in print mode without starting an agent turn,
// spending quota, or leaving a conversation behind.
type UsageReport struct {
	Description string       `json:"description,omitempty"`
	Groups      []UsageGroup `json:"groups"`
}

// UsageGroup is one quota group (for example "Gemini Models" or "Claude and GPT models").
type UsageGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Buckets     []UsageBucket `json:"buckets"`
}

// UsageBucket is one rolling quota window inside a UsageGroup (such as "5h" or "weekly").
type UsageBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description,omitempty"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
}

type agyPrintEnvelope struct {
	Status   string `json:"status"`
	Error    string `json:"error"`
	NumTurns int    `json:"num_turns"`
	Command  *struct {
		Name string          `json:"name"`
		Data json.RawMessage `json:"data"`
	} `json:"command"`
}

// Usage fetches account quota information from agy without spending quota or starting a model turn.
// Callers must confirm agy is signed in first (via SignedIn): a signed-out agy blocks for 60s waiting
// for OAuth in print mode.
func (a *AntigravityACP) Usage(ctx context.Context) (*UsageReport, error) {
	raw, err := a.runPrintCommand(ctx, "usage")
	if err != nil {
		return nil, err
	}
	var report UsageReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, fmt.Errorf("decode Antigravity usage: %w", err)
	}
	return &report, nil
}

// Credits fetches the remaining AI credit balance from agy without spending quota or starting a model turn.
// Callers must confirm agy is signed in first (via SignedIn).
func (a *AntigravityACP) Credits(ctx context.Context) (float64, error) {
	raw, err := a.runPrintCommand(ctx, "credits")
	if err != nil {
		return 0, err
	}
	var data struct {
		RemainingCredits *float64 `json:"remaining_credits"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return 0, fmt.Errorf("decode Antigravity credits: %w", err)
	}
	if data.RemainingCredits == nil {
		return 0, errors.New("Antigravity credits payload omitted remaining_credits")
	}
	return *data.RemainingCredits, nil
}

// runPrintCommand runs a read-only agy slash command in print mode (`agy -p /<name> --output-format json`)
// and returns its structured command.data payload. It runs inside NeoSwitch's guarded workspace and
// rejects any envelope that started a turn or did not match the requested command, so older agy releases
// without non-interactive slash commands fail safely.
func (a *AntigravityACP) runPrintCommand(ctx context.Context, name string) (json.RawMessage, error) {
	if a.cwd != "" {
		if err := os.MkdirAll(a.cwd, 0o700); err != nil {
			return nil, fmt.Errorf("prepare Antigravity workspace: %w", err)
		}
		if err := ensureToolGuard(a.cwd); err != nil {
			return nil, fmt.Errorf("install Antigravity tool guard: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, a.path, "-p", "/"+name, "--output-format", "json")
	if a.cwd != "" {
		cmd.Dir = a.cwd
	}
	cmd.Env = acpEnv(os.Environ())
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	// Discard stderr: agy may log local paths or raw internal diagnostics that NeoSwitch never echoes.
	runErr := cmd.Run()
	payload := bytes.TrimSpace(stdout.Bytes())
	var env agyPrintEnvelope
	if len(payload) > 0 && json.Unmarshal(payload, &env) == nil {
		if env.Error != "" {
			return nil, fmt.Errorf("agy /%s: %s", name, env.Error)
		}
		if runErr == nil {
			if env.Status != "SUCCESS" || env.NumTurns != 0 || env.Command == nil || env.Command.Name != name {
				return nil, fmt.Errorf("agy /%s returned an unexpected response", name)
			}
			return env.Command.Data, nil
		}
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("agy /%s: %w", name, ctx.Err())
		}
		return nil, fmt.Errorf("agy /%s failed: %w", name, runErr)
	}
	return nil, fmt.Errorf("agy /%s returned invalid JSON", name)
}

// Account returns the signed-in account reported by `agy login --status` (agy 1.5.28+),
// without reading agy's OAuth tokens or keyring directly. When agy's version is known to be
// older than 1.5.28, it returns ErrAccountStatusUnsupported without invoking `agy login --status`.
func (a *AntigravityACP) Account(ctx context.Context) (*AccountInfo, error) {
	ver := a.AgentVersion()
	if ver == "" {
		ver = a.probeAgentVersion(ctx)
	}
	if ver != "" && daemon.NewerVersion(agyAccountMinVersion, ver) {
		return nil, ErrAccountStatusUnsupported
	}
	if a.cwd != "" {
		if err := os.MkdirAll(a.cwd, 0o700); err != nil {
			return nil, fmt.Errorf("prepare Antigravity workspace: %w", err)
		}
		if err := ensureToolGuard(a.cwd); err != nil {
			return nil, fmt.Errorf("install Antigravity tool guard: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, a.path, "login", "--status")
	if a.cwd != "" {
		cmd.Dir = a.cwd
	}
	cmd.Env = acpEnv(os.Environ())
	var stdout limitedBuffer
	stdout.limit = maxAccountOutputBytes
	cmd.Stdout = &stdout
	// Discard stderr: agy may log local paths or raw internal diagnostics that NeoSwitch never echoes.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("agy login --status: %w", ctx.Err())
		}
		return nil, fmt.Errorf("agy login --status failed: %w", err)
	}
	return parseAntigravityAccount(stdout.String())
}

// probeAgentVersion runs `agy --version` once to learn the installed CLI version when
// ACP initialize has not populated it yet.
func (a *AntigravityACP) probeAgentVersion(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, a.path, "--version")
	cmd.Env = acpEnv(os.Environ())
	var stdout limitedBuffer
	stdout.limit = maxAccountOutputBytes
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return ""
	}
	for _, field := range strings.Fields(stdout.String()) {
		if _, ok := daemon.ParseVersion(field); ok {
			a.setAgentVersion(field)
			return field
		}
	}
	return ""
}

// parseAntigravityAccount extracts the account identifier and optional auth method from
// `agy login --status` stdout (for example `Signed in as user@example.com (Google OAuth).`
// or `Signed in as user@corp.com (Application Default Credentials (ADC)).`).
func parseAntigravityAccount(stdout string) (*AccountInfo, error) {
	for _, raw := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "Signed in as ") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "Signed in as "), "."))
		account := rest
		method := ""
		// Split on the first " (" when closed by ")" so nested parentheses such as
		// "Application Default Credentials (ADC)" stay inside AuthMethod.
		if strings.HasSuffix(rest, ")") {
			if idx := strings.Index(rest, " ("); idx >= 0 {
				account = strings.TrimSpace(rest[:idx])
				method = strings.TrimSpace(rest[idx+2 : len(rest)-1])
			}
		}
		if !validAccountToken(account) {
			return nil, errors.New("agy login --status returned an invalid account")
		}
		if method != "" && !validAccountLabel(method) {
			return nil, errors.New("agy login --status returned an invalid auth method")
		}
		return &AccountInfo{Account: account, AuthMethod: method}, nil
	}
	return nil, errors.New("agy login --status did not report an account")
}

func validAccountToken(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func validAccountLabel(s string) bool {
	if len(s) > 128 {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// limitedBuffer keeps up to limit bytes while discarding the rest without error so a child process never blocks or receives SIGPIPE.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remain := b.limit - b.buf.Len()
	if remain > 0 {
		if len(p) > remain {
			b.buf.Write(p[:remain])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }
