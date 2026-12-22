package reloader

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVtyshCoalesceUsesSiblingCoalescer(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required by vtysh-coalesce")
	}

	root := t.TempDir()
	bindir := filepath.Join(root, "vtysh-bin")
	if err := os.Mkdir(bindir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyTestFile(t, "vtysh-coalesce", filepath.Join(bindir, "vtysh"), 0o755)
	copyTestFile(t, "frr-coalesce.py", filepath.Join(root, "frr-coalesce.py"), 0o755)

	captureDir := t.TempDir()
	argsFile := filepath.Join(captureDir, "args")
	configFile := filepath.Join(captureDir, "applied.conf")
	fakeVtysh := filepath.Join(captureDir, "fake-vtysh")
	writeTestFile(t, fakeVtysh, `#!/bin/sh
printf '%s\n' "$@" > "$CAPTURE_ARGS"
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-f" ]; then
    cp "$2" "$CAPTURE_FILE"
    exit 0
  fi
  shift
done
exit 2
`, 0o755)

	inputFile := filepath.Join(captureDir, "input.conf")
	writeTestFile(t, inputFile, `router bgp 65000
 neighbor 192.0.2.1 remote-as 65001
exit
router bgp 65000
 neighbor 192.0.2.2 remote-as 65002
exit
`, 0o600)

	cmd := exec.Command(filepath.Join(bindir, "vtysh"), "-f", inputFile)
	cmd.Env = append(os.Environ(),
		"CAPTURE_ARGS="+argsFile,
		"CAPTURE_FILE="+configFile,
		"FRR_COALESCE_TMPDIR="+captureDir,
		"FRR_VTYSH="+fakeVtysh,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("vtysh-coalesce failed: %v\n%s", err, output)
	}

	applied, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	want := `router bgp 65000
 neighbor 192.0.2.1 remote-as 65001
 neighbor 192.0.2.2 remote-as 65002
exit
`
	if string(applied) != want {
		t.Fatalf("applied config mismatch:\n got:\n%s\nwant:\n%s", applied, want)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), inputFile) {
		t.Fatalf("vtysh received the original config instead of the coalesced file:\n%s", args)
	}
}

func copyTestFile(t *testing.T, source, destination string, mode os.FileMode) {
	t.Helper()
	contents, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, destination, string(contents), mode)
}

func writeTestFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}
