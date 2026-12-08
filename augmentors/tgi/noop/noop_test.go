package noop

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNoopABIAndSmokeFlag(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler unavailable")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("shared library test supports macOS and Linux")
	}
	dir := t.TempDir()
	run := func(args ...string) []byte {
		t.Helper()
		out, err := exec.Command(cc, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("cc %v: %v\n%s", args, err, out)
		}
		return out
	}
	shared, extension := "-shared", ".so"
	if runtime.GOOS == "darwin" {
		shared, extension = "-dynamiclib", ".dylib"
	}
	library := filepath.Join(dir, "libsfa_node_noop"+extension)
	run("-std=c11", "-Wall", "-Wextra", "-Werror", "-fPIC", "-fvisibility=hidden", shared, "smartfeed_noop.c", "-o", library)
	smoke := filepath.Join(dir, "smoke")
	run("-std=c11", "-Wall", "-Wextra", "-Werror", "../augment_one_frame.c", library, "-Wl,-rpath,"+dir, "-o", smoke)
	output, err := exec.Command(smoke, "--noop").CombinedOutput()
	if err != nil || !strings.Contains(string(output), "Y, U, V verified") {
		t.Fatalf("noop smoke: %v\n%s", err, output)
	}
	if output, err := exec.Command(smoke).CombinedOutput(); err == nil {
		t.Fatalf("normal smoke accepted no rendering: %s", output)
	}
	contract := filepath.Join(dir, "contract")
	run("-std=c11", "-Wall", "-Wextra", "-Werror", "-I..", "testdata/contract.c", library, "-Wl,-rpath,"+dir, "-o", contract)
	if output, err := exec.Command(contract).CombinedOutput(); err != nil {
		t.Fatalf("ABI contract: %v\n%s", err, output)
	}
}
