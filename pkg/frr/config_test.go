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

// fakeVtysh records the arguments it was called with and can emulate the two
// kinds of output a configuration load produces.
const fakeVtyshConfig = `#!/bin/sh
set -u
log="${VTYSH_FAKE_DIR:?}"
printf '%s\n' "$*" > "$log/args"
if [ -n "${VTYSH_FAKE_REJECT:-}" ]; then
  printf '%% Unknown command: %s\n' "$VTYSH_FAKE_REJECT"
fi
if [ -n "${VTYSH_FAKE_NOTES:-}" ]; then
  printf '%% Configuration applied with notes:\n'
  printf 'No changes found to be committed!\n'
fi
exit "${VTYSH_FAKE_EXIT:-0}"
`

func fakeVtyshBin(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "vtysh")
	if err := os.WriteFile(bin, []byte(fakeVtyshConfig), 0o755); err != nil {
		t.Fatalf("write fake vtysh: %v", err)
	}
	return bin, dir
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "frr.conf")

	if err := writeFileAtomic(path, []byte("router bgp 65000\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "router bgp 65000\n" {
		t.Errorf("content = %q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}

	// A second write replaces the content and leaves no temporary files.
	if err := writeFileAtomic(path, []byte("router bgp 65001\n")); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "router bgp 65001\n" {
		t.Errorf("content after rewrite = %q", got)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "frr.conf" {
			t.Errorf("leftover file %q", e.Name())
		}
	}
}

func TestApplyWritesAndDoesNotReload(t *testing.T) {
	dir := t.TempDir()
	f := &FileConfig{
		Path:   filepath.Join(dir, "frr.conf"),
		Reload: ReloadNone,
	}
	if err := f.Apply(context.Background(), "leaf1", []byte("hostname leaf1\n")); err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, err := os.ReadFile(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hostname leaf1\n" {
		t.Errorf("content = %q", got)
	}
}

func TestApplyLoadsTheFileWithVtysh(t *testing.T) {
	bin, dir := fakeVtyshBin(t)
	path := filepath.Join(dir, "frr.conf")
	f := &FileConfig{
		Path:   path,
		Reload: ReloadVtysh,
		Vtysh:  bin,
	}
	t.Setenv("VTYSH_FAKE_DIR", dir)

	if err := f.Apply(context.Background(), "leaf1", []byte("hostname leaf1\n")); err != nil {
		t.Fatalf("apply: %v", err)
	}
	args, err := os.ReadFile(filepath.Join(dir, "args"))
	if err != nil {
		t.Fatalf("vtysh was not called: %v", err)
	}
	if got := strings.TrimSpace(string(args)); !strings.Contains(got, "-f "+path) {
		t.Errorf("vtysh called with %q, want -f %s", got, path)
	}
}

func TestApplyIgnoresConfigurationAppliedWithNotes(t *testing.T) {
	bin, dir := fakeVtyshBin(t)
	t.Setenv("VTYSH_FAKE_DIR", dir)
	t.Setenv("VTYSH_FAKE_NOTES", "1")

	f := &FileConfig{Path: filepath.Join(dir, "frr.conf"), Vtysh: bin}
	if err := f.Apply(context.Background(), "leaf1", []byte("hostname leaf1\n")); err != nil {
		t.Fatalf("a no-op re-apply must not be an error: %v", err)
	}
}

func TestApplyReportsRejectedLines(t *testing.T) {
	bin, dir := fakeVtyshBin(t)
	t.Setenv("VTYSH_FAKE_DIR", dir)
	t.Setenv("VTYSH_FAKE_REJECT", "bogus-command")

	f := &FileConfig{Path: filepath.Join(dir, "frr.conf"), Vtysh: bin}
	err := f.Apply(context.Background(), "leaf1", []byte("bogus-command\n"))
	if err == nil {
		t.Fatal("expected a rejected command to be reported")
	}
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) {
		t.Fatalf("error is %T: %v", err, err)
	}
	if len(cmdErr.Rejected) != 1 || !strings.Contains(cmdErr.Rejected[0], "bogus-command") {
		t.Fatalf("rejected = %q", cmdErr.Rejected)
	}
}

func TestReloadCommandRuns(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "reloaded")
	f := &FileConfig{
		Path:    filepath.Join(dir, "frr.conf"),
		Reload:  ReloadCommand,
		Command: []string{"touch", marker},
		Timeout: 5 * time.Second,
	}
	if err := f.Apply(context.Background(), "leaf1", []byte("hostname leaf1\n")); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the reload command did not run: %v", err)
	}
}

func TestReloadCommandIsRequired(t *testing.T) {
	dir := t.TempDir()
	f := &FileConfig{
		Path:   filepath.Join(dir, "frr.conf"),
		Reload: ReloadCommand,
	}
	err := f.Apply(context.Background(), "leaf1", []byte("hostname leaf1\n"))
	if err == nil || !strings.Contains(err.Error(), "no command") {
		t.Fatalf("expected a configuration error, got %v", err)
	}
}
