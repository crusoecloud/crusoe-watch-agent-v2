package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "gitlab.com/crusoeenergy/schemas/api/island/v2/observability"
)

func TestWithDefaultPort(t *testing.T) {
	assert.Empty(t, withDefaultPort(""))
	assert.Equal(t, "loc.cwa-coord.test:443", withDefaultPort("loc.cwa-coord.test"))
	assert.Equal(t, "loc.cwa-coord.test:8443", withDefaultPort("loc.cwa-coord.test:8443"))
	assert.Equal(t, "[fd00::1]:443", withDefaultPort("[fd00::1]"))
	assert.Equal(t, "[fd00::1]:443", withDefaultPort("fd00::1"))
	assert.Equal(t, "[fd00::1]:8443", withDefaultPort("[fd00::1]:8443"))
}

// coordinatorStub is a TLS gRPC server that records the TLS server name and the
// :authority of the calls it receives.
type coordinatorStub struct {
	addr  string
	roots *x509.CertPool

	mu         sync.Mutex
	serverName string
	authority  string
}

func (s *coordinatorStub) seen() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.serverName, s.authority
}

// startCoordinatorStub serves on a loopback port with a certificate for dnsName
// and for the loopback address.
func startCoordinatorStub(t *testing.T, dnsName string) *coordinatorStub {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: dnsName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{dnsName},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	stub := &coordinatorStub{addr: listener.Addr().String(), roots: x509.NewCertPool()}
	stub.roots.AddCert(parsed)

	cert := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	serverTLS := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			stub.mu.Lock()
			stub.serverName = hello.ServerName
			stub.mu.Unlock()

			return cert, nil
		},
	}

	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(serverTLS)),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			meta, _ := metadata.FromIncomingContext(stream.Context())
			if values := meta.Get(":authority"); len(values) > 0 {
				stub.mu.Lock()
				stub.authority = values[0]
				stub.mu.Unlock()
			}

			return status.Error(codes.Unimplemented, "stub")
		}),
	)

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(server.Stop)

	return stub
}

// callCoordinator makes one RPC through newCoordinatorConn and returns what the stub saw.
func callCoordinator(t *testing.T, stub *coordinatorStub, coordAddr, dialAddr string) (string, string) {
	t.Helper()

	conn, err := newCoordinatorConn(coordAddr, dialAddr,
		&tls.Config{RootCAs: stub.roots, MinVersion: tls.VersionTLS12},
		bearerToken{token: func() string { return "t" }})
	require.NoError(t, err)

	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err = conn.Invoke(ctx, "/stub.Service/Method", &emptypb.Empty{}, &emptypb.Empty{})
	require.Equal(t, codes.Unimplemented, status.Code(err), "the call must reach the stub: %v", err)

	return stub.seen()
}

// With a dial address the connection goes there, while the TLS server name and
// :authority still come from the coordinator address.
func TestNewCoordinatorConn_DialAddress(t *testing.T) {
	const coordAddr = "cwa-coordinator.test:443"

	stub := startCoordinatorStub(t, "cwa-coordinator.test")
	serverName, authority := callCoordinator(t, stub, coordAddr, stub.addr)

	assert.Equal(t, "cwa-coordinator.test", serverName)
	assert.Equal(t, coordAddr, authority)
}

func TestNewCoordinatorConn_NoDialAddress(t *testing.T) {
	stub := startCoordinatorStub(t, "cwa-coordinator.test")
	_, authority := callCoordinator(t, stub, stub.addr, "")

	assert.Equal(t, stub.addr, authority, "without a dial address the target is the authority")
}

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
