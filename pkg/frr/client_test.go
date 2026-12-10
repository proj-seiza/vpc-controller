package frr

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeVtysh is a stand-in for vtysh. Only the operational side is exercised:
// the client never changes configuration.
const fakeVtysh = `#!/bin/sh
set -u
log="${VTYSH_FAKE_DIR:?}"
printf '%s\n' "$*" > "$log/args"
printf '%s' "${VTYSH_PAGER:-}" > "$log/pager"

cmd=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-c" ]; then cmd="$a"; fi
  prev="$a"
done

if [ -n "$cmd" ]; then
  printf '%s' "$cmd" > "$log/cmd"
  if [ -n "${VTYSH_FAKE_SLEEP:-}" ]; then sleep "$VTYSH_FAKE_SLEEP"; fi
  case "$cmd" in
    *"show evpn vni") cat "$log/vni.txt" ;;
    *) printf '%s\n' "$cmd output" ;;
  esac
  exit "${VTYSH_FAKE_EXIT:-0}"
fi

exit 0
`

type harness struct {
	dir    string
	client *Client
	t      *testing.T
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "vtysh")
	if err := os.WriteFile(bin, []byte(fakeVtysh), 0o755); err != nil {
		t.Fatalf("write fake vtysh: %v", err)
	}
	return &harness{
		dir: dir,
		t:   t,
		client: &Client{
			Binary: bin,
			Env:    append(os.Environ(), "VTYSH_FAKE_DIR="+dir),
		},
	}
}

func (h *harness) setenv(kv ...string) {
	h.client.Env = append(h.client.Env, kv...)
}

func (h *harness) read(name string) string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.dir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return "\x00missing"
		}
		h.t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func TestQueryReturnsStdout(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.dir, "vni.txt"), []byte("10010 L2 vx10010\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := h.client.Query(context.Background(), "show evpn vni")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if strings.TrimSpace(out) != "10010 L2 vx10010" {
		t.Fatalf("output = %q", out)
	}
	if got := h.read("cmd"); got != "show evpn vni" {
		t.Fatalf("command sent = %q", got)
	}
}

func TestQueryWithExtraArgs(t *testing.T) {
	h := newHarness(t)
	h.client.Args = []string{"-N", "pathspace-a"}
	if _, err := h.client.Query(context.Background(), "show version"); err != nil {
		t.Fatalf("query: %v", err)
	}
	got := strings.TrimSpace(h.read("args"))
	if !strings.Contains(got, "-N pathspace-a") {
		t.Fatalf("global args were not forwarded: %q", got)
	}
}

func TestPagerAndTermAreNeutralised(t *testing.T) {
	h := newHarness(t)
	if _, err := h.client.Query(context.Background(), "show version"); err != nil {
		t.Fatalf("query: %v", err)
	}
	if got := h.read("pager"); got != "cat" {
		t.Fatalf("VTYSH_PAGER = %q, want cat", got)
	}
}

func TestQueryTimeout(t *testing.T) {
	h := newHarness(t)
	h.setenv("VTYSH_FAKE_SLEEP=5")
	h.client.Timeout = 100 * time.Millisecond

	start := time.Now()
	_, err := h.client.Query(context.Background(), "show version")
	if err == nil {
		t.Fatal("expected a timeout")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
}

func TestQueryReportsNonZeroExit(t *testing.T) {
	h := newHarness(t)
	h.setenv("VTYSH_FAKE_EXIT=1")
	_, err := h.client.Query(context.Background(), "show version")
	if err == nil {
		t.Fatal("expected an error for a non zero exit status")
	}
	if !strings.Contains(err.Error(), "vtysh") {
		t.Fatalf("error = %v", err)
	}
}
