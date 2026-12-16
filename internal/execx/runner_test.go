package execx

import (
	"context"
	"strings"
	"testing"
)

func TestCommandSpecFormatRedaction(t *testing.T) {
	spec := CommandSpec{
		Name: "raidcom",
		Args: []string{"-login", "storageadmin", "SuperSecret123!", "-I100"},
		Env:  []string{"HORCMINST=100", "VSP_PASSWORD=topsecret"},
		User: "dsan001",
	}
	preview := spec.FormatCommand()
	if strings.Contains(preview, "SuperSecret123!") {
		t.Errorf("login password leaked in FormatCommand: %s", preview)
	}
	if strings.Contains(preview, "topsecret") {
		t.Errorf("env password leaked in FormatCommand: %s", preview)
	}
	if !strings.Contains(preview, "[as dsan001]") || !strings.Contains(preview, "storageadmin ***") {
		t.Errorf("unexpected preview: %s", preview)
	}
}

func TestOSRunnerEcho(t *testing.T) {
	r := NewOSRunner(false, nil)
	res, err := r.Run(context.Background(), CommandSpec{
		Name: "sh",
		Args: []string{"-c", "echo $TEST_VSPCTL_VAR"},
		Env:  []string{"TEST_VSPCTL_VAR=hitachi5600h"},
	})
	if err != nil {
		t.Fatalf("OSRunner.Run failed: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != "hitachi5600h" {
		t.Errorf("got stdout %q, want hitachi5600h", res.Stdout)
	}
}
