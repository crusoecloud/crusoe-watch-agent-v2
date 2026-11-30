package identity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "gitlab.com/crusoeenergy/schemas/api/island/v2/observability"
)

func TestDetectInstallType(t *testing.T) {
	t.Run("kubernetes when env var set", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
		assert.Equal(t, pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES, detectInstallType())
	})

	t.Run("unspecified when no env and no file", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		assert.Equal(t, pb.CwaInstallType_CWA_INSTALL_TYPE_UNSPECIFIED, detectInstallType())
	})
}

func TestDetectInstallType_KubernetesWins(t *testing.T) {
	// Even if install-mode file existed, K8s env var takes precedence.
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	assert.Equal(t, pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES, detectInstallType())
}

func TestErrNoVMID(t *testing.T) {
	assert.NotNil(t, errNoVMID)
	assert.Equal(t, "could not read VM UUID from DMI files or dmidecode", errNoVMID.Error())
}

func TestReadVMID_FailsGracefully(t *testing.T) {
	// On dev machines, DMI files and dmidecode won't be available.
	_, err := readVMID(context.Background())
	if err == nil {
		return // running on a Linux VM where DMI is readable
	}

	assert.ErrorIs(t, err, errNoVMID)
}

func TestReadVMID_RespectsContextCancellation(t *testing.T) {
	// readVMID tries DMI files first (no context check), then falls back to dmidecode.
	// On CI/VM runners where DMI files are readable, readVMID succeeds before
	// reaching the context-aware dmidecode path, so we skip in that case.
	if _, err := readVMID(context.Background()); err == nil {
		t.Skip("DMI files are readable; context cancellation only affects dmidecode fallback")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	_, err := readVMID(ctx)
	assert.Error(t, err)
}

func TestNewResolver(t *testing.T) {
	r := NewResolver(t.TempDir())
	assert.NotNil(t, r)
}

func TestRegisteredFor_FalseWhenNoFile(t *testing.T) {
	r := NewResolver(t.TempDir())
	assert.False(t, r.registeredFor("vm-a"))
}

// A persisted agent_id must be readable again, so a restart doesn't re-register.
func TestPersistAgentIDRoundTrips(t *testing.T) {
	r := NewResolver(filepath.Join(t.TempDir(), "state"))

	require.NoError(t, r.PersistAgentID("d6e5c1e3-d404-4caa-87f2-007a01e0813a", "vm-a"))
	assert.True(t, r.registeredFor("vm-a"))

	data, err := os.ReadFile(r.agentIDPath)
	require.NoError(t, err)
	assert.Equal(t, "d6e5c1e3-d404-4caa-87f2-007a01e0813a", strings.TrimSpace(string(data)))
}

// An image clone keeps the source VM's .agent-id and must register again.
func TestRegisteredFor(t *testing.T) {
	r := NewResolver(t.TempDir())
	require.NoError(t, os.WriteFile(r.agentIDPath, []byte("agent-1\n"), 0o600))
	assert.False(t, r.registeredFor("vm-a"), "no .agent-vm-id: register again")

	require.NoError(t, r.PersistAgentID("agent-1", "vm-a"))
	assert.True(t, r.registeredFor("vm-a"))
	assert.True(t, r.registeredFor("VM-A"), "DMI case does not matter")
	assert.False(t, r.registeredFor("vm-b"), "a clone has another vm_id")
}

func TestReadProjectID(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want string
	}{
		{"set", "proj-123", "proj-123"},
		{"unset", "", ""},
		{"whitespace trimmed", "  proj-123\n", "proj-123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envProjectID, tc.env)
			assert.Equal(t, tc.want, readProjectID())
		})
	}
}

func TestReadClusterID(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want string
	}{
		{"set", "cluster-123", "cluster-123"},
		{"unset", "", ""},
		{"whitespace trimmed", "  cluster-123\n", "cluster-123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envClusterID, tc.env)
			assert.Equal(t, tc.want, readClusterID())
		})
	}
}

func TestOSVersionFrom(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "ubuntu",
			content: "PRETTY_NAME=\"Ubuntu 22.04.4 LTS\"\nID=ubuntu\nVERSION_ID=\"22.04\"\n",
			want:    "ubuntu-22.04",
		},
		{
			name:    "unquoted values",
			content: "ID=debian\nVERSION_ID=12\n",
			want:    "debian-12",
		},
		{
			name:    "comments and blank lines ignored",
			content: "# a comment\n\nID=rhel\n\nVERSION_ID=\"9.4\"\n",
			want:    "rhel-9.4",
		},
		{
			name:    "missing VERSION_ID",
			content: "ID=arch\n",
			want:    "",
		},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, osVersionFrom(tc.content))
		})
	}
}

func TestReadRegion(t *testing.T) {
	cases := []struct {
		name     string
		nodeName string
		want     string
	}{
		{"crusoe FQDN", "myhost.us-east1-a.compute.internal", "us-east1-a"},
		{"two-segment FQDN", "host.us-east1-a", "us-east1-a"},
		{"short hostname", "myhost", ""},
		{"empty", "", ""},
		{"whitespace", "   ", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envNodeName, tc.nodeName)
			assert.Equal(t, tc.want, readRegion())
		})
	}
}
