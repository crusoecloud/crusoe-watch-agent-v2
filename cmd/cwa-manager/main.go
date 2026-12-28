// Package main is the entry point for cwa-manager.
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/bugreport"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/command"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/credential"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/health"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/heartbeat"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/identity"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/upgrade"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/vector"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/version"
	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/watcher"
	pb "gitlab.com/crusoeenergy/schemas/api/island/v2/observability"
)

const (
	defaultCoordinatorAddr = "cwa-coordinator.crusoecloud.com:443"
	coordinatorAddrEnv     = "CWA_COORDINATOR_ADDR" // set by the VM installer outside prod
	coordinatorDialAddrEnv = "CWA_COORDINATOR_DIAL_ADDR"
	defaultCoordinatorPort = "443"
	nodeNameEnv            = "NODE_NAME"
	retryDelay             = 30 * time.Second
	retryJitter            = 30 * time.Second

	defaultStateDir      = "/etc/crusoe"
	logsEndpointFile     = ".logs-endpoint"
	metricsEndpointFile  = ".metrics-endpoint"
	ingestionBlockedFile = ".ingestion-blocked"
	rateLimitFile        = ".rate-limit.json"
	commandStoreDir      = ".commands" // per-execution crash-recovery records
	secretsDir           = "secrets"
	credentialFile       = "token"             // K8s only: Vector's directory secret
	monitoringTokenFile  = ".monitoring-token" // legacy static credential (credentials.cleanup)
)

// bearerToken sends `authorization: Bearer <current credential>` on every RPC.
type bearerToken struct{ token func() string }

func (b bearerToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + b.token()}, nil
}

func (bearerToken) RequireTransportSecurity() bool { return true }

func main() {
	if err := run(); err != nil {
		slog.Error("fatal error", "error", err)
		os.Exit(1)
	}
}

func run() error {
	coordAddr := flag.String("coordinator", getEnvOrDefault(coordinatorAddrEnv, defaultCoordinatorAddr),
		"cwa-coordinator gRPC address")
	coordDialAddr := flag.String("coordinator-dial", os.Getenv(coordinatorDialAddrEnv),
		"host[:port] to open the cwa-coordinator connection to; empty uses -coordinator")
	dumpVectorCfg := flag.Bool("dump-vector-config", false, "print generated Vector config to stdout and exit")
	flag.Parse()

	// The agent owns VM Vector config generation.
	vmCfg := vector.VMConfig{
		GPUType:   vector.DetectGPU(),
		EnableCME: getEnvBool("CME_ENABLED", true),
	}

	if *dumpVectorCfg {
		out, genErr := vector.GenerateVM(vmCfg)
		if genErr != nil {
			return fmt.Errorf("generating vector config: %w", genErr)
		}

		if _, writeErr := os.Stdout.Write(out); writeErr != nil {
			return fmt.Errorf("writing vector config to stdout: %w", writeErr)
		}

		return nil
	}

	return runAgent(*coordAddr, withDefaultPort(*coordDialAddr), vmCfg)
}

// withDefaultPort returns addr with the default coordinator port when it has none.
func withDefaultPort(addr string) string {
	if addr == "" {
		return ""
	}

	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}

	// A bare IPv6 literal may come in brackets, which JoinHostPort adds itself.
	return net.JoinHostPort(strings.Trim(addr, "[]"), defaultCoordinatorPort)
}

func runAgent(coordAddr, dialAddr string, vmCfg vector.VMConfig) error {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	logger.Info("cwa-manager starting", "version", version.Version)

	// Every file cwa-manager writes lives here. On K8s it is a mounted volume,
	// since the container's root filesystem is read-only.
	stateDir := getEnvOrDefault("CWA_STATE_DIR", defaultStateDir)

	resolver := identity.NewResolver(stateDir)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ident, err := resolver.Resolve(ctx)
	if err != nil {
		return fmt.Errorf("resolving identity: %w", err)
	}

	logger.Info("identity resolved", "vm_id", ident.VMID, "install_type", ident.InstallType.String(),
		"agent_id", ident.AgentID, "region", ident.Region)

	deps := buildDeps(ident, vmCfg, stateDir)

	cpMode := getEnvBool("CMKV2_CP_ENABLED", false)

	// The credential must resolve before the code writes the Vector config that
	// references it. CP cells have no service account and no coordinator.
	var creds *credential.Refresher
	if !cpMode {
		creds, err = newRefresher(ctx, logger, ident.InstallType, deps.VMConfigPath)
		if err != nil {
			return err
		}
	}

	// On K8s, build the in-cluster client once and share it between the config watcher and the bug-report generator.
	var k8sRT *k8sRuntime
	if ident.InstallType == pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES {
		if k8sRT = newK8sRuntime(logger); k8sRT != nil {
			deps.SecretDeleter = k8sRT
		}
	}

	if configWatcher := startDataPlane(ctx, deps, k8sRT, logger); configWatcher != nil {
		deps.Watcher = configWatcher
		// Vector reads the secret file only on a config reload. A manager
		// restart can refresh the file while Vector holds an older credential,
		// so reload once here.
		if creds != nil {
			creds.SetReload(configWatcher.Reload)
			configWatcher.Reload()
		}
	}

	if creds != nil {
		go creds.Run(ctx)
	}

	// CMKv2 CP cell mode runs the data plane only (no coordinator, token, or heartbeat).
	if cpMode {
		runControlPlaneCell(ctx, ident.InstallType, logger)

		return nil
	}

	return runCoordinatorAgent(ctx, coordAddr, dialAddr, vmCfg, ident, resolver, deps, k8sRT, creds, logger)
}

// newCoordinatorConn opens the gRPC connection to cwa-coordinator. A non-empty
// dialAddr is where the connection goes, with no proxy, as for uploads; TLS and
// :authority still use coordAddr.
func newCoordinatorConn(
	coordAddr, dialAddr string, tlsCfg *tls.Config, creds credentials.PerRPCCredentials,
) (*grpc.ClientConn, error) {
	target := coordAddr
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithPerRPCCredentials(creds),
	}

	if dialAddr != "" {
		target = dialAddr

		opts = append(opts, grpc.WithAuthority(coordAddr), grpc.WithNoProxy())
	}

	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("connecting to coordinator: %w", err)
	}

	return conn, nil
}

// runCoordinatorAgent runs the normal (non-CP) agent: coordinator auth, command loop, heartbeat.
func runCoordinatorAgent(
	ctx context.Context, coordAddr, dialAddr string, vmCfg vector.VMConfig,
	ident *identity.Identity, resolver *identity.Resolver,
	deps command.Deps, k8sRT *k8sRuntime, creds *credential.Refresher, logger *slog.Logger,
) error {
	conn, err := newCoordinatorConn(
		coordAddr, dialAddr, &tls.Config{MinVersion: tls.VersionTLS12}, bearerToken{token: creds.Token})
	if err != nil {
		return err
	}

	if dialAddr != "" {
		logger.Info("coordinator connection uses a dial address", "dial_addr", dialAddr)
	}

	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			logger.Warn("error closing connection", "error", closeErr)
		}
	}()

	runnerExpected := reportRunnerExpected(ctx, ident.InstallType, vmCfg.GPUType, k8sRT, logger)
	loop := heartbeat.NewLoop(ident, newHealthCollector(ident, runnerExpected, logger), conn, logger)
	wireCommands(loop, deps, k8sRT, coordAddr, dialAddr, creds, ident, logger)

	// Layer 2: recover commands a hard stop interrupted, before the loop starts.
	command.RecoverInterrupted(deps.Store, loop, logger)

	startHealthServer(ctx, ident.InstallType, loop, logger)

	heartbeatLoop(ctx, coordAddr, ident, loop, resolver, creds, logger)
	logger.Info("cwa-manager shutdown complete")

	return nil
}

// wireCommands gives the loop its command surface: the bug-report uploader, the
// cwa-updater client, and the dispatcher.
func wireCommands(
	loop *heartbeat.Loop, deps command.Deps, k8sRT *k8sRuntime,
	coordAddr, dialAddr string, creds *credential.Refresher, ident *identity.Identity, logger *slog.Logger,
) {
	uploadURL := "https://" + strings.TrimSuffix(coordAddr, ":443") + "/upload"
	uploader := bugreport.NewHTTPUploader(uploadURL, dialAddr, creds, ident.VMID, os.Getenv(nodeNameEnv))

	// cwa-updater owns the upgrade; cwa-manager hands its own off and reports back.
	updater := upgrade.NewUnixClient(getEnvOrDefault(upgrade.SocketEnv, upgrade.DefaultSocketPath))
	if ident.InstallType == pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES {
		updater = upgrade.NewClient(
			getEnvOrDefault(upgrade.HostEnv, upgrade.DefaultHost),
			getEnvOrDefault(upgrade.PortEnv, upgrade.DefaultPort),
		)
	}

	loop.SetUpgradeStatus(updater)
	loop.SetDispatcher(buildDispatcher(loop, deps, k8sRT, uploader, updater, ident, logger))
}

// noHeartbeatReporter is the health Reporter for CP cell mode (no heartbeat loop); reports "never heartbeated".
type noHeartbeatReporter struct{}

func (noHeartbeatReporter) LastHeartbeat() time.Time { return time.Time{} }

// runControlPlaneCell runs cwa-manager in CP cell mode: serve health and block until shutdown.
func runControlPlaneCell(ctx context.Context, installType pb.CwaInstallType, logger *slog.Logger) {
	logger.Info("cmkv2 CP cell mode: data-plane only; no token/coordinator/heartbeat")
	startHealthServer(ctx, installType, noHeartbeatReporter{}, logger)
	<-ctx.Done()
	logger.Info("cwa-manager shutdown complete")
}

// startHealthServer serves cwa-manager's own /health in the background.
func startHealthServer(
	ctx context.Context,
	installType pb.CwaInstallType,
	reporter health.Reporter,
	logger *slog.Logger,
) {
	// On K8s, bind all interfaces so kubelet and cwa-updater can reach the pod.
	host := "127.0.0.1"
	if installType == pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES {
		host = ""
	}

	addr := host + ":" + getEnvOrDefault(health.PortEnv, health.DefaultPort)
	srv := health.NewServer(addr, reporter, logger)

	go func() {
		if err := srv.Run(ctx); err != nil && ctx.Err() == nil {
			logger.Error("health server stopped", "error", err)
		}
	}()
}

// newHealthCollector builds the heartbeat health collector, polling the report-runner
// only on hosts where it's deployed and passing nil to omit it elsewhere.
func newHealthCollector(ident *identity.Identity, runnerExpected bool, logger *slog.Logger) *health.Collector {
	if !runnerExpected {
		return health.NewCollector(logger, ident.InstallType, nil)
	}

	socket := getEnvOrDefault(bugreport.EnvSocketPath, bugreport.DefaultSocketPath)
	reportDir := getEnvOrDefault(bugreport.EnvReportDir, bugreport.DefaultReportDir)

	return health.NewCollector(logger, ident.InstallType, bugreport.NewRunnerClient(socket, reportDir))
}

// reportRunnerExpected reports whether the report-runner bug-report collector is deployed on this host.
func reportRunnerExpected(
	ctx context.Context, installType pb.CwaInstallType, gpu vector.GPUType, k8sRT *k8sRuntime, logger *slog.Logger,
) bool {
	switch installType {
	case pb.CwaInstallType_CWA_INSTALL_TYPE_SYSTEMD:
		return gpu == vector.GPUNvidia
	case pb.CwaInstallType_CWA_INSTALL_TYPE_DOCKER:
		return gpu == vector.GPUNvidia || gpu == vector.GPUAMD
	case pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES:
		return k8sRT != nil && k8sRT.bundledDriver(ctx, logger)
	case pb.CwaInstallType_CWA_INSTALL_TYPE_UNSPECIFIED:
		return false
	default:
		return false
	}
}

// buildDeps assembles command.Deps, restoring the last-applied endpoints and
// blocked state so a restart doesn't revert to defaults.
func buildDeps(ident *identity.Identity, vmCfg vector.VMConfig, stateDir string) command.Deps {
	logsPath := filepath.Join(stateDir, logsEndpointFile)
	metricsPath := filepath.Join(stateDir, metricsEndpointFile)
	blockedPath := filepath.Join(stateDir, ingestionBlockedFile)
	rateLimitPath := filepath.Join(stateDir, rateLimitFile)

	vmCfg.LogsEndpoint = command.LoadEndpoint(logsPath)
	vmCfg.MetricsEndpoint = command.LoadEndpoint(metricsPath)
	vmCfg.IngestionBlocked = command.LoadIngestionBlocked(blockedPath)
	vmCfg.RateLimits = command.LoadRateLimits(rateLimitPath)

	return command.Deps{
		InstallType:         ident.InstallType,
		VMCfg:               vmCfg,
		VMConfigPath:        getEnvOrDefault("VECTOR_CONFIG_PATH", defaultVectorConfigPath),
		Store:               command.NewExecStore(filepath.Join(stateDir, commandStoreDir)),
		LogsStatePath:       logsPath,
		MetricsStatePath:    metricsPath,
		BlockedStatePath:    blockedPath,
		RateLimitStatePath:  rateLimitPath,
		MonitoringTokenPath: filepath.Join(stateDir, secretsDir, monitoringTokenFile),
	}
}

// newRefresher builds and primes the credential provider. It must run before
// the Vector config that references the file.
func newRefresher(
	ctx context.Context, logger *slog.Logger, installType pb.CwaInstallType, configPath string,
) (*credential.Refresher, error) {
	creds, err := credential.New(logger, credentialPath(installType, configPath))
	if err != nil {
		return nil, fmt.Errorf("resolving credential: %w", err)
	}

	if err := creds.Init(ctx); err != nil {
		return nil, fmt.Errorf("initializing credential: %w", err)
	}

	logger.Info("credential resolved", "source", creds.Source())

	return creds, nil
}

// credentialPath returns the file that holds the active credential for Vector.
// VMs keep the token in the environment, so only K8s writes the file. The file
// sits beside the Vector config on the crusoe-shared emptyDir.
func credentialPath(installType pb.CwaInstallType, configPath string) string {
	if installType != pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES {
		return ""
	}

	return filepath.Join(filepath.Dir(configPath), secretsDir, credentialFile)
}

// startDataPlane writes the VM Vector config at startup, or on K8s launches
// the watcher (returned for command wiring) that regenerates it continuously.
func startDataPlane(
	ctx context.Context, deps command.Deps, k8sRT *k8sRuntime, logger *slog.Logger,
) *watcher.Watcher {
	switch deps.InstallType {
	case pb.CwaInstallType_CWA_INSTALL_TYPE_KUBERNETES:
		if k8sRT == nil {
			return nil
		}

		return k8sRT.startWatcher(
			ctx, logger, deps.VMCfg.LogsEndpoint, deps.VMCfg.MetricsEndpoint,
			deps.VMCfg.IngestionBlocked, deps.VMCfg.RateLimits,
		)
	case pb.CwaInstallType_CWA_INSTALL_TYPE_DOCKER, pb.CwaInstallType_CWA_INSTALL_TYPE_SYSTEMD:
		if err := writeVMConfig(deps.VMCfg, deps.VMConfigPath); err != nil {
			// Degraded, not fatal: Vector keeps its previous config.
			logger.Error("failed to write vector config at startup", "error", err)
		}
	case pb.CwaInstallType_CWA_INSTALL_TYPE_UNSPECIFIED:
	}

	return nil
}

// buildDispatcher wires the command dispatcher with all command handlers.
func buildDispatcher(
	loop *heartbeat.Loop, deps command.Deps, k8sRT *k8sRuntime, uploader command.Uploader,
	updater *upgrade.Client, ident *identity.Identity, logger *slog.Logger,
) *command.Dispatcher {
	disp := command.NewDispatcher(loop, deps.Store, logger)
	disp.Register(command.ConfigApplyCommand, command.NewConfigApply(deps))
	disp.Register(command.ConfigGetCommand, command.NewConfigGet(deps))
	disp.Register(command.IngestionBlockCommand, command.NewIngestionBlock(deps, true))
	disp.Register(command.IngestionUnblockCommand, command.NewIngestionBlock(deps, false))
	disp.Register(command.RateLimitSetCommand, command.NewRateLimitSet(deps))
	disp.Register(command.UpgradeExecuteCommand, command.NewUpgradeExecute(
		updater,
		func() string { return ident.AgentID },
		command.WithUpgradeNotifier(loop.MarkUpgradeHandedOff),
	))
	disp.Register(command.ConfigureUpdaterCommand, command.NewConfigureUpdater(updater))

	// report.bug is only registered when a platform generator could be built;
	// otherwise the agent runs degraded and the command is acked as FAILED.
	if gen, opts := buildGenerator(deps, k8sRT, logger); gen != nil {
		disp.Register(command.ReportBugCommand, command.NewReportBug(gen, uploader, opts...))
	}

	return disp
}

// credentialRejecter is the part of the credential provider the RPC error path
// needs.
type credentialRejecter interface{ Reject() }

// rejectCredential swaps to the monitoring token when the coordinator refuses
// the current one, so the reconnect uses a credential it accepts.
func rejectCredential(creds credentialRejecter, err error) {
	code := status.Code(err)
	if code == codes.Unauthenticated || code == codes.PermissionDenied {
		creds.Reject()
	}
}

// retryWait returns retryDelay plus a random jitter in [0, retryJitter) so a mass
// disconnect does not cause the whole fleet to reconnect and heartbeat in lockstep.
func retryWait() time.Duration {
	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(retryJitter)))
	if err != nil {
		return retryDelay
	}

	return retryDelay + time.Duration(jitter.Int64())
}

func heartbeatLoop(
	ctx context.Context,
	coordAddr string,
	ident *identity.Identity,
	loop *heartbeat.Loop,
	resolver *identity.Resolver,
	creds *credential.Refresher,
	logger *slog.Logger,
) {
	for ctx.Err() == nil {
		if err := registerIfNeeded(ctx, ident, loop, resolver, logger); err != nil {
			if ctx.Err() != nil {
				return
			}

			rejectCredential(creds, err)

			wait := retryWait()
			logger.Error("registration failed, retrying", "error", err, "retry_in", wait)

			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}

			continue
		}

		logger.Info("starting heartbeat loop", "coordinator", coordAddr)

		if err := loop.Run(ctx); err != nil && ctx.Err() == nil {
			rejectCredential(creds, err)

			wait := retryWait()
			logger.Error("heartbeat stream failed, reconnecting", "error", err, "retry_in", wait)

			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
	}
}

func registerIfNeeded(
	ctx context.Context,
	ident *identity.Identity,
	loop *heartbeat.Loop,
	resolver *identity.Resolver,
	logger *slog.Logger,
) error {
	if ident.AgentID != "" {
		return nil
	}

	logger.Info("no agent_id found, registering with coordinator")

	agentID, err := loop.Register(ctx)
	if err != nil {
		return fmt.Errorf("registration: %w", err)
	}

	ident.AgentID = agentID
	logger.Info("registered", "agent_id", agentID)

	if persistErr := resolver.PersistAgentID(agentID, ident.VMID); persistErr != nil {
		logger.Warn("failed to persist agent_id (will re-register on restart)", "error", persistErr)
	}

	return nil
}

// writeVMConfig generates the VM Vector config and atomically writes it.
func writeVMConfig(vmCfg vector.VMConfig, path string) error {
	out, err := vector.GenerateVM(vmCfg)
	if err != nil {
		return fmt.Errorf("generating vector config: %w", err)
	}

	if err := vector.WriteConfigFile(path, out); err != nil {
		return fmt.Errorf("writing vector config: %w", err)
	}

	return nil
}
