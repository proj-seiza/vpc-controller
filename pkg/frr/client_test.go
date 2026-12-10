package frr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeVtysh is a stand-in for vtysh. It behaves like the real one in the ways
// the client depends on:
//
//   - with -c it runs one operational command and prints the result on stdout;
//   - without -c it reads configuration lines from the stdin pipe, which is
//     exactly the pipe this package uses to push configuration.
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
  case "$cmd" in
    *"show bgp l2vpn evpn summary") cat "$log/peers.txt" ;;
    *"show evpn vni") cat "$log/vni.txt" ;;
    *) printf '%s\n' "$cmd output" ;;
  esac
  exit "${VTYSH_FAKE_QUERY_EXIT:-0}"
fi

cat > "$log/stdin"
if [ -n "${VTYSH_FAKE_SLEEP:-}" ]; then sleep "$VTYSH_FAKE_SLEEP"; fi
if [ -n "${VTYSH_FAKE_REJECT:-}" ]; then
  printf '%% Unknown command: %s\n' "$VTYSH_FAKE_REJECT"
fi
if [ -n "${VTYSH_FAKE_NOTES:-}" ]; then
  printf '%% Configuration applied with notes:\n'
  printf 'No changes found to be committed!\n'
fi
exit "${VTYSH_FAKE_EXIT:-0}"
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

func TestApplyWritesConfigurationToThePipe(t *testing.T) {
	h := newHarness(t)
	err := h.client.Apply(context.Background(), []string{
		"router bgp 65000",
		"bgp router-id 10.0.0.11",
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}

	got := h.read("stdin")
	want := "configure terminal\nrouter bgp 65000\nbgp router-id 10.0.0.11\nend\n"
	if got != want {
		t.Fatalf("stdin pipe\n got: %q\nwant: %q", got, want)
	}
}

func TestApplySkipsBlanksAndComments(t *testing.T) {
	h := newHarness(t)
	err := h.client.Apply(context.Background(), []string{
		"",
		"# this is a comment",
		"router bgp 65000",
		"   ",
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	got := h.read("stdin")
	want := "configure terminal\nrouter bgp 65000\nend\n"
	if got != want {
		t.Fatalf("stdin pipe\n got: %q\nwant: %q", got, want)
	}
}

func TestApplyWithNoCommandsDoesNotRunVtysh(t *testing.T) {
	h := newHarness(t)
	if err := h.client.Apply(context.Background(), []string{"", "# nothing"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := h.read("args"); got != "\x00missing" {
		t.Fatalf("vtysh was executed with args %q", got)
	}
}

func TestApplyDetectsRejectedCommands(t *testing.T) {
	h := newHarness(t)
	h.setenv("VTYSH_FAKE_REJECT=bogus-command")

	err := h.client.Apply(context.Background(), []string{"bogus-command"})
	if err == nil {
		t.Fatal("expected an error for a rejected command")
	}
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) {
		t.Fatalf("error is %T, want *CommandError: %v", err, err)
	}
	if len(cmdErr.Rejected) != 1 || !strings.Contains(cmdErr.Rejected[0], "bogus-command") {
		t.Fatalf("rejected lines = %q", cmdErr.Rejected)
	}
}

// FRR 10 reports an idempotent re-apply as "applied with notes"; that must not
// be treated as a rejected command.
func TestApplyAcceptsConfigurationAppliedWithNotes(t *testing.T) {
	h := newHarness(t)
	h.setenv("VTYSH_FAKE_NOTES=1")

	if err := h.client.Apply(context.Background(), []string{"router bgp 65000"}); err != nil {
		t.Fatalf("a no-op re-apply must not be an error: %v", err)
	}
}

func TestApplyStillRejectsRealErrorsNextToNotes(t *testing.T) {
	h := newHarness(t)
	h.setenv("VTYSH_FAKE_NOTES=1", "VTYSH_FAKE_REJECT=bogus-command")

	err := h.client.Apply(context.Background(), []string{"bogus-command"})
	if err == nil {
		t.Fatal("expected an error")
	}
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) {
		t.Fatalf("error is %T: %v", err, err)
	}
	if len(cmdErr.Rejected) != 1 || !strings.Contains(cmdErr.Rejected[0], "bogus-command") {
		t.Fatalf("rejected = %q", cmdErr.Rejected)
	}
}

func TestApplyReportsNonZeroExit(t *testing.T) {
	h := newHarness(t)
	h.setenv("VTYSH_FAKE_EXIT=1")

	err := h.client.Apply(context.Background(), []string{"router bgp 65000"})
	if err == nil {
		t.Fatal("expected an error for a non zero exit status")
	}
	if !strings.Contains(err.Error(), "vtysh (pipe)") {
		t.Fatalf("error = %v", err)
	}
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
	if err := h.client.Apply(context.Background(), []string{"router bgp 65000"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := h.read("pager"); got != "cat" {
		t.Fatalf("VTYSH_PAGER = %q, want cat", got)
	}
}

func TestTimeout(t *testing.T) {
	h := newHarness(t)
	h.setenv("VTYSH_FAKE_SLEEP=5")
	h.client.Timeout = 100 * time.Millisecond

	start := time.Now()
	err := h.client.Apply(context.Background(), []string{"router bgp 65000"})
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

func TestDryRunRecordsAndDoesNotExecute(t *testing.T) {
	h := newHarness(t)
	h.client.DryRun = true

	if err := h.client.Apply(context.Background(), []string{"router bgp 65000", "vrf vrf-red"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := h.read("args"); got != "\x00missing" {
		t.Fatalf("dry run executed vtysh with args %q", got)
	}
	recorded := h.client.Recorded()
	want := []string{"router bgp 65000", "vrf vrf-red"}
	if len(recorded) != len(want) {
		t.Fatalf("recorded = %q, want %q", recorded, want)
	}
	for i := range want {
		if recorded[i] != want[i] {
			t.Fatalf("recorded = %q, want %q", recorded, want)
		}
	}
}

func TestRejectedLines(t *testing.T) {
	out := "line 2: % Unknown command: foo\nrouter bgp 65000\n% vrf vrf-red not found\n"
	got := rejectedLines(out)
	if len(got) != 2 {
		t.Fatalf("rejected = %q", got)
	}
	if !strings.Contains(got[0], "Unknown command: foo") {
		t.Errorf("first = %q", got[0])
	}
	if got[1] != "vrf vrf-red not found" {
		t.Errorf("second = %q", got[1])
	}
}
