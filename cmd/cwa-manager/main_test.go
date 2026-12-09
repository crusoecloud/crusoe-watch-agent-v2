package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "gitlab.com/crusoeenergy/schemas/api/island/v2/observability"
)

// The manager writes the credential beside the Vector config on the
// crusoe-shared volume. Vector mounts that volume at /etc/vector and reads
// <mount>/secrets/token (internal/vector.credentialSecretsPath). The two paths
// must stay in step.
func TestCredentialPath(t *testing.T) {
	const configPath = "/etc/crusoe/shared/vector.yaml"

	assert.Equal(t, "/etc/crusoe/shared/secrets/token",
		credentialPath(pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES, configPath))

	for _, installType := range []pb.CwaInstallType{
		pb.CwaInstallType_CWA_INSTALL_TYPE_SYSTEMD,
		pb.CwaInstallType_CWA_INSTALL_TYPE_DOCKER,
		pb.CwaInstallType_CWA_INSTALL_TYPE_UNSPECIFIED,
	} {
		assert.Empty(t, credentialPath(installType, configPath), "only K8s writes the credential file")
	}
}

type rejecterFunc func()

func (f rejecterFunc) Reject() { f() }

// The heartbeat loop wraps coordinator errors before this check runs, so the
// gRPC code must survive the wrapping. Only a refusal swaps the credential.
func TestRejectCredential(t *testing.T) {
	rejected := 0
	creds := rejecterFunc(func() { rejected++ })

	wrapped := fmt.Errorf("heartbeat receive loop: %w",
		fmt.Errorf("stream recv: %w", status.Error(codes.Unauthenticated, "bad token")))
	rejectCredential(creds, wrapped)
	assert.Equal(t, 1, rejected, "a wrapped unauthenticated error must swap the credential")

	rejectCredential(creds, status.Error(codes.PermissionDenied, "forbidden"))
	assert.Equal(t, 2, rejected)

	rejectCredential(creds, status.Error(codes.Unavailable, "down"))
	rejectCredential(creds, nil)
	assert.Equal(t, 2, rejected, "other errors must keep the credential")
}
