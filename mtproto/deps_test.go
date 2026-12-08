package mtproto

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNoTgDependency checks that mtproto does not import the generated tg
// package, directly or not: tg takes several GB of memory to compile, and
// the MTProto layer needs nothing from it. Tests may import tg.
func TestNoTgDependency(t *testing.T) {
	if testing.Short() {
		t.Skip("Runs go list")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("No go binary")
	}

	out, err := exec.Command(goBin, "list", "-deps", "-f", "{{.ImportPath}}", ".").CombinedOutput()
	require.NoError(t, err, "go list:\n%s", out)
	for _, pkg := range strings.Fields(string(out)) {
		require.False(t, pkg == "github.com/gotd/td/tg" || strings.HasPrefix(pkg, "github.com/gotd/td/tg/"),
			"mtproto must not depend on %s", pkg)
	}
}
