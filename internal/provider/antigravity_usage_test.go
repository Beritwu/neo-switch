package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runFakePrintCommand(mode string) {
	// Verify Claude Code secrets are stripped from agy's environment.
	if os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("CLAUDE_CODE_SESSION_ID") != "" {
		fmt.Fprintln(os.Stderr, "leaked Claude Code env")
		os.Exit(9)
	}
	cmdArg := ""
	if len(os.Args) > 2 {
		cmdArg = os.Args[2]
	}
	switch mode {
	case "usage-ok":
		switch cmdArg {
		case "/usage":
			fmt.Print(`{"conversation_id":"","status":"SUCCESS","num_turns":0,"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 4 Neon, Gemini 3.8 Flash","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.94,"reset_time":"2026-12-02T07:04:22Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.77,"reset_time":"2026-11-25T12:04:22Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5, GPT-OSS 120B","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`)
		case "/credits":
			fmt.Print(`{"conversation_id":"","status":"SUCCESS","num_turns":0,"command":{"name":"credits","data":{"remaining_credits":12.5}}}`)
		default:
			os.Exit(2)
		}
	case "usage-old-agy":
		// Simulates an older agy that ran a model turn instead of a read-only slash command.
		fmt.Print(`{"conversation_id":"c1","status":"SUCCESS","response":"Sorry","num_turns":1}`)
	case "usage-error":
		fmt.Fprintln(os.Stderr, "secret-account@example.com /Users/private")
		fmt.Print(`{"status":"ERROR","error":"no account quota for API keys","num_turns":0}`)
		os.Exit(2)
	case "usage-slow":
		time.Sleep(10 * time.Second)
	case "credits-missing-field":
		fmt.Print(`{"status":"SUCCESS","num_turns":0,"command":{"name":"credits","data":{}}}`)
	default:
		os.Exit(1)
	}
}

func fakeUsageProvider(t *testing.T, mode string) *AntigravityACP {
	t.Helper()
	t.Setenv(fakeACPEnv, mode)
	return &AntigravityACP{
		path:  os.Args[0],
		agent: defaultACPAgent,
		model: DefaultModel,
		cwd:   filepath.Join(t.TempDir(), "agy-workspace"),
	}
}

func TestAntigravityUsageAndCredits(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-secret")
	a := fakeUsageProvider(t, "usage-ok")

	report, err := a.Usage(context.Background())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if len(report.Groups) != 2 {
		t.Fatalf("got %d groups, want 2", len(report.Groups))
	}
	if report.Groups[0].Name != "Gemini Models" || len(report.Groups[0].Buckets) != 2 {
		t.Fatalf("unexpected first group: %+v", report.Groups[0])
	}
	if report.Groups[0].Buckets[1].Window != "5h" || report.Groups[0].Buckets[1].RemainingFraction != 0.77 {
		t.Fatalf("unexpected 5h bucket: %+v", report.Groups[0].Buckets[1])
	}
	// Tool guard must have been installed in a.cwd.
	if _, err := os.Stat(filepath.Join(a.cwd, ".agents", "hooks.json")); err != nil {
		t.Fatalf("expected tool guard in workspace: %v", err)
	}

	credits, err := a.Credits(context.Background())
	if err != nil {
		t.Fatalf("Credits: %v", err)
	}
	if credits != 12.5 {
		t.Fatalf("credits = %v, want 12.5", credits)
	}
}

func TestAntigravityUsageRejectsOldAgyTurn(t *testing.T) {
	a := fakeUsageProvider(t, "usage-old-agy")
	if _, err := a.Usage(context.Background()); err == nil {
		t.Fatal("expected error when agy ran a model turn")
	}
}

func TestAntigravityUsageErrorDoesNotLeakStderr(t *testing.T) {
	a := fakeUsageProvider(t, "usage-error")
	_, err := a.Usage(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "no account quota") {
		t.Fatalf("expected envelope error, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-account") {
		t.Fatalf("leaked stderr in error: %v", err)
	}
}

func TestAntigravityUsageTimeout(t *testing.T) {
	a := fakeUsageProvider(t, "usage-slow")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := a.Usage(ctx); err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestAntigravityCreditsMissingField(t *testing.T) {
	a := fakeUsageProvider(t, "credits-missing-field")
	if _, err := a.Credits(context.Background()); err == nil {
		t.Fatal("expected error for missing remaining_credits")
	}
}

func runFakeAccountCommand(mode string) {
	if os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("CLAUDE_CODE_SESSION_ID") != "" {
		fmt.Fprintln(os.Stderr, "leaked Claude Code env")
		os.Exit(9)
	}
	if os.Args[1] == "--version" {
		if v := os.Getenv("FAKE_AGY_VERSION"); v != "" {
			fmt.Println(v)
			os.Exit(0)
		}
		fmt.Println("1.5.31")
		os.Exit(0)
	}
	if marker := os.Getenv("FAKE_ACCOUNT_CALLED"); marker != "" {
		_ = os.WriteFile(marker, []byte("called\n"), 0o600)
	}
	if len(os.Args) < 3 || os.Args[2] != "--status" {
		os.Exit(2)
	}
	switch mode {
	case "account-oauth":
		fmt.Println("Signed in as alice@gmail.com (Google OAuth).")
	case "account-adc":
		fmt.Println("Signed in as alice@corp.com (Application Default Credentials (ADC)).")
	case "account-plain":
		fmt.Println("Signed in as alice@example.com.")
	case "account-no-email":
		fmt.Println("Signed in (Google OAuth).")
	case "account-error":
		fmt.Fprintln(os.Stderr, "secret-account@example.com /Users/private")
		os.Exit(1)
	case "account-slow":
		time.Sleep(10 * time.Second)
	default:
		os.Exit(2)
	}
}

func TestParseAntigravityAccount(t *testing.T) {
	validCases := []struct {
		name       string
		stdout     string
		wantAcct   string
		wantMethod string
	}{
		{
			name:       "google oauth",
			stdout:     "Signed in as alice@gmail.com (Google OAuth).\n",
			wantAcct:   "alice@gmail.com",
			wantMethod: "Google OAuth",
		},
		{
			name:       "nested parentheses in ADC method",
			stdout:     "Signed in as alice@corp.com (Application Default Credentials (ADC)).\n",
			wantAcct:   "alice@corp.com",
			wantMethod: "Application Default Credentials (ADC)",
		},
		{
			name:       "no parenthetical",
			stdout:     "Signed in as alice@example.com.\n",
			wantAcct:   "alice@example.com",
			wantMethod: "",
		},
		{
			name:       "preceded by notice line",
			stdout:     "Update available\nSigned in as bob@example.com (Enterprise SSO).\n",
			wantAcct:   "bob@example.com",
			wantMethod: "Enterprise SSO",
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := parseAntigravityAccount(tc.stdout)
			if err != nil {
				t.Fatalf("parseAntigravityAccount: %v", err)
			}
			if info.Account != tc.wantAcct || info.AuthMethod != tc.wantMethod {
				t.Fatalf("got %+v, want Account=%q AuthMethod=%q", info, tc.wantAcct, tc.wantMethod)
			}
		})
	}

	invalidCases := []struct {
		name   string
		stdout string
	}{
		{"empty", ""},
		{"signed in without account", "Signed in (Google OAuth).\n"},
		{"api key", "Signed in via Gemini API key (env).\n"},
		{"enterprise gateway", "Signed in via Enterprise LLM Gateway (gw).\n"},
		{"adc without email", "Already authenticated via Application Default Credentials (ADC).\n"},
		{"ansi escape in account", "Signed in as \x1b[31malice@gmail.com\x1b[0m (Google OAuth).\n"},
		{"c1 control in account", "Signed in as alice\u0085@gmail.com (Google OAuth).\n"},
		{"bidi override in account", "Signed in as alice‮@gmail.com (Google OAuth).\n"},
		{"bidi override in method", "Signed in as alice@gmail.com (Google‮ OAuth).\n"},
		{"space in account", "Signed in as alice smith (Google OAuth).\n"},
		{"too long account", "Signed in as " + strings.Repeat("a", 257) + " (Google OAuth).\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if info, err := parseAntigravityAccount(tc.stdout); err == nil {
				t.Fatalf("expected error for %q, got %+v", tc.stdout, info)
			}
		})
	}
}

func TestAntigravityAccount(t *testing.T) {
	t.Run("fetches account, strips Claude env, and installs workspace tool guard", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-secret")
		a := fakeUsageProvider(t, "account-oauth")

		info, err := a.Account(context.Background())
		if err != nil {
			t.Fatalf("Account: %v", err)
		}
		if info.Account != "alice@gmail.com" || info.AuthMethod != "Google OAuth" {
			t.Fatalf("got %+v", info)
		}
		if _, err := os.Stat(filepath.Join(a.cwd, ".agents", "hooks.json")); err != nil {
			t.Fatalf("expected tool guard in workspace: %v", err)
		}
	})

	t.Run("nested parentheses in ADC method", func(t *testing.T) {
		a := fakeUsageProvider(t, "account-adc")
		info, err := a.Account(context.Background())
		if err != nil {
			t.Fatalf("Account: %v", err)
		}
		if info.Account != "alice@corp.com" || info.AuthMethod != "Application Default Credentials (ADC)" {
			t.Fatalf("got %+v", info)
		}
	})

	t.Run("error never leaks stderr", func(t *testing.T) {
		a := fakeUsageProvider(t, "account-error")
		_, err := a.Account(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "secret-account") || strings.Contains(err.Error(), "/Users/private") {
			t.Fatalf("leaked stderr in error: %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		a := fakeUsageProvider(t, "account-slow")
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		if _, err := a.Account(ctx); err == nil {
			t.Fatal("expected timeout error")
		}
	})

	t.Run("skips login --status when agy version from --version is older than 1.5.28", func(t *testing.T) {
		t.Setenv("FAKE_AGY_VERSION", "1.5.27")
		marker := filepath.Join(t.TempDir(), "account-called")
		t.Setenv("FAKE_ACCOUNT_CALLED", marker)
		a := fakeUsageProvider(t, "account-oauth")
		_, err := a.Account(context.Background())
		if !errors.Is(err, ErrAccountStatusUnsupported) {
			t.Fatalf("got %v, want ErrAccountStatusUnsupported", err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatal("older agy must not invoke `agy login --status`")
		}
	})

	t.Run("learns agy version from ACP SignedIn handshake and skips older agy", func(t *testing.T) {
		t.Setenv("FAKE_ACP_VERSION", "1.5.27")
		marker := filepath.Join(t.TempDir(), "account-called")
		t.Setenv("FAKE_ACCOUNT_CALLED", marker)
		a := newFakeACP(t, "ok")
		signed, _, err := a.SignedIn(context.Background())
		if err != nil || !signed {
			t.Fatalf("SignedIn: signed=%v err=%v", signed, err)
		}
		if got := a.AgentVersion(); got != "1.5.27" {
			t.Fatalf("AgentVersion() = %q, want 1.5.27", got)
		}
		_, err = a.Account(context.Background())
		if !errors.Is(err, ErrAccountStatusUnsupported) {
			t.Fatalf("got %v, want ErrAccountStatusUnsupported", err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatal("older agy learned via ACP must not invoke `agy login --status`")
		}
	})
}
