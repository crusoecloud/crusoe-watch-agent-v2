package watcher

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2/internal/vector"
)

const (
	configMapName      = "crusoe-custom-metrics-config"
	configMapNamespace = "crusoe-monitoring"

	reconcileDebounce = 2 * time.Second

	envNodeName = "NODE_NAME"
)

var errCacheSyncFailed = errors.New("timed out waiting for informer cache sync")

// Node label keys used to populate vector.NodeLabels.
const (
	nodeLabelVMID         = "crusoe.ai/instance.id"
	nodeLabelNodepoolID   = "crusoe.ai/nodepool.id"
	nodeLabelInstanceType = "node.kubernetes.io/instance-type"
	nodeLabelPodID        = "crusoe.ai/pod.id"
	nodeLabelProjectID    = "crusoe.ai/project.id"
	nodeLabelHostname     = "kubernetes.io/hostname"
)

// Config holds all parameters the watcher needs to run.
type Config struct {
	NodeName   string           // Kubernetes node name (from downward API or hostname)
	ConfigPath string           // Output path for Vector config, e.g. /etc/vector/vector.yaml
	K8sCfg     vector.K8sConfig // NodeLabels populated by watcher at startup
	Logger     *slog.Logger
}

// Watcher watches Kubernetes pod events and ConfigMap changes, regenerates
// the Vector config, and writes it to disk for Vector to reload.
type Watcher struct {
	cfg Config

	client      kubernetes.Interface
	podInformer cache.SharedIndexInformer
	cmInformer  cache.SharedIndexInformer

	reconcileCh chan struct{}

	mu          sync.Mutex
	lastHash    [sha256.Size]byte
	lastMapHash [sha256.Size]byte // CMKv2 CP uid_map.csv content hash (change detection)
	forceWrite  bool              // rewrite even when the generated config is unchanged

	slurmctldActive slurmctldCheck

	logger *slog.Logger
}

// New creates a Watcher. The caller must provide a Kubernetes client.
func New(cfg Config, client kubernetes.Interface) *Watcher {
	return &Watcher{
		cfg:             cfg,
		client:          client,
		reconcileCh:     make(chan struct{}, 1),
		slurmctldActive: newSlurmctldCheck(),
		logger:          cfg.Logger,
	}
}

// Run starts informers and blocks until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) error {
	w.logger.Info("watcher starting", "node", w.cfg.NodeName)

	// CMKv2 CP: seed uid_map.csv before any config is written so Vector never starts against a missing file.
	if w.snapshotCfg().CMKv2CPEnabled {
		w.seedUIDMap(ctx)

		// Keep the local DLQ of unattributable CP records cycling (replay) and bounded (size cap).
		go w.runCPDLQ(ctx)
	}

	// Preserve existing config on disk as baseline so Vector can start before we reach the K8s API.
	// If no config exists yet, write a fallback with static components.
	hasExisting := w.loadExistingConfigHash()
	if !hasExisting {
		if err := w.writeBaseConfig(); err != nil {
			return fmt.Errorf("writing fallback vector config: %w", err)
		}

		w.logger.Info("fallback vector config written", "path", w.cfg.ConfigPath)
	} else {
		w.logger.Info("using existing vector config as baseline", "path", w.cfg.ConfigPath)
	}

	// Resolve node labels, retrying until the API is reachable and the
	// crusoe.ai/* identity labels are applied (both lag on a fresh node).
	nodeLabels := w.resolveNodeLabels(ctx, nodeReadRetryInterval, nodeLabelWaitCap)

	w.mu.Lock()
	w.cfg.K8sCfg.NodeLabels = nodeLabels
	w.mu.Unlock()
	w.logger.Info("node labels resolved",
		"vm_id", nodeLabels.VMID,
		"nodepool_id", nodeLabels.NodepoolID,
	)

	// Create and start informers.
	w.setupInformers()

	go w.podInformer.Run(ctx.Done())

	syncFns := []cache.InformerSynced{w.podInformer.HasSynced}
	if w.cmInformer != nil { // nil in CP cell mode (custom-metrics informer skipped)
		go w.cmInformer.Run(ctx.Done())
		syncFns = append(syncFns, w.cmInformer.HasSynced)
	}

	synced := cache.WaitForCacheSync(ctx.Done(), syncFns...)
	if !synced {
		return errCacheSyncFailed
	}

	w.logger.Info("informer caches synced")

	// Bootstrap: generate full config from current cluster state.
	w.reconcile(ctx)

	// Block on event-driven reconcile loop.
	w.reconcileLoop(ctx)

	return nil
}

// ResolveNodeName returns the Kubernetes node name from the NODE_NAME env var
// (set via the downward API) or falls back to os.Hostname.
func ResolveNodeName() (string, error) {
	if name := os.Getenv(envNodeName); name != "" {
		return name, nil
	}

	name, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("hostname fallback: %w", err)
	}

	return name, nil
}

// ReadNodeLabels reads Crusoe-specific labels from the Kubernetes node object.
func ReadNodeLabels(ctx context.Context, client kubernetes.Interface, nodeName string) (vector.NodeLabels, error) {
	node, err := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return vector.NodeLabels{}, fmt.Errorf("getting node %q: %w", nodeName, err)
	}

	labels := node.Labels

	return vector.NodeLabels{
		VMID:         labels[nodeLabelVMID],
		NodepoolID:   labels[nodeLabelNodepoolID],
		InstanceType: labels[nodeLabelInstanceType],
		PodID:        labels[nodeLabelPodID],
		ProjectID:    labels[nodeLabelProjectID],
		Hostname:     labels[nodeLabelHostname],
		ScrapeLabels: nodeScrapeLabels(labels),
	}, nil
}

// nodeScrapeLabels returns the node labels with the names sanitized the way
// Prometheus labelmap does, for the kubelet scrapes.
func nodeScrapeLabels(labels map[string]string) map[string]string {
	scrapeLabels := make(map[string]string, len(labels))
	for key, val := range labels {
		scrapeLabels[vector.SanitizeName(key)] = val
	}

	return scrapeLabels
}

const (
	nodeReadRetryInterval = 2 * time.Second
	nodeLabelWaitCap      = 2 * time.Minute
)

// resolveNodeLabels retries the node read every retryInterval until the API is
// reachable and the crusoe.ai/* identity labels are populated, giving up after waitCap.
func (w *Watcher) resolveNodeLabels(ctx context.Context, retryInterval, waitCap time.Duration) vector.NodeLabels {
	deadline := time.Now().Add(waitCap)

	for {
		labels, err := ReadNodeLabels(ctx, w.client, w.cfg.NodeName)
		switch {
		case err != nil:
			w.logger.Warn("reading node labels failed; retrying", "error", err)
		case labels.VMID != "" && labels.NodepoolID != "":
			return labels
		case time.Now().After(deadline):
			w.logger.Warn("crusoe.ai identity labels still empty; proceeding without them",
				"vm_id", labels.VMID, "nodepool_id", labels.NodepoolID)

			return labels
		default:
			w.logger.Info("waiting for crusoe.ai identity labels")
		}

		select {
		case <-ctx.Done():
			return labels
		case <-time.After(retryInterval):
		}
	}
}

// ---------------------------------------------------------------------------
// Informer setup
// ---------------------------------------------------------------------------

func (w *Watcher) setupInformers() {
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(_ any) { w.triggerReconcile() },
		UpdateFunc: func(_, _ any) { w.triggerReconcile() },
		DeleteFunc: func(_ any) { w.triggerReconcile() },
	}

	// Pod informer: all namespaces, filtered to pods on this node.
	podLW := cache.NewListWatchFromClient(
		w.client.CoreV1().RESTClient(),
		"pods",
		corev1.NamespaceAll,
		fields.OneTermEqualSelector("spec.nodeName", w.cfg.NodeName),
	)
	w.podInformer = cache.NewSharedIndexInformer(podLW, &corev1.Pod{}, 0, cache.Indexers{})

	if _, err := w.podInformer.AddEventHandler(handler); err != nil {
		w.logger.Error("failed to add pod event handler", "error", err)
	}

	// ConfigMap informer for custom metrics — skipped in CP cell mode (no custom metrics, no RBAC).
	if w.cfg.K8sCfg.CMKv2CPEnabled {
		return
	}

	cmLW := cache.NewListWatchFromClient(
		w.client.CoreV1().RESTClient(),
		"configmaps",
		configMapNamespace,
		fields.OneTermEqualSelector("metadata.name", configMapName),
	)
	w.cmInformer = cache.NewSharedIndexInformer(cmLW, &corev1.ConfigMap{}, 0, cache.Indexers{})

	if _, err := w.cmInformer.AddEventHandler(handler); err != nil {
		w.logger.Error("failed to add configmap event handler", "error", err)
	}
}

func (w *Watcher) triggerReconcile() {
	select {
	case w.reconcileCh <- struct{}{}:
	default:
		// Reconcile already pending.
	}
}

// SetIngestionEndpoints applies control-plane-originated log and metric
// endpoint overrides (from a config.apply command); an empty value means no
// override for that sink kind. They are stored on the watcher so they survive
// subsequent data-plane-driven reconciles (pod/ConfigMap events), then a
// reconcile is triggered to regenerate and rewrite the Vector config.
func (w *Watcher) SetIngestionEndpoints(logs, metrics string) {
	w.mu.Lock()
	w.cfg.K8sCfg.LogsEndpoint = logs
	w.cfg.K8sCfg.MetricsEndpoint = metrics
	w.mu.Unlock()

	w.logger.Info("ingestion endpoints updated", "logs", logs, "metrics", metrics)
	w.triggerReconcile()
}

// SetIngestionBlocked applies a control-plane ingestion block or unblock (from
// ingestion.block/unblock commands). Like the endpoint overrides, the flag is
// stored on the watcher so it survives subsequent data-plane reconciles, then
// a reconcile is triggered to regenerate and rewrite the Vector config.
func (w *Watcher) SetIngestionBlocked(blocked bool) {
	w.mu.Lock()
	w.cfg.K8sCfg.IngestionBlocked = blocked
	w.mu.Unlock()

	w.logger.Info("ingestion blocked state updated", "blocked", blocked)
	w.triggerReconcile()
}

// SetRateLimits applies control-plane forwarding rate limits (from
// rate_limit.set commands): limits maps a sink name to its cap in requests per
// minute, with the vector.RateLimitAll key as the default for unlisted sinks.
// The map is stored on the watcher so it survives subsequent data-plane reconciles.
func (w *Watcher) SetRateLimits(limits map[string]int) {
	w.mu.Lock()
	w.cfg.K8sCfg.RateLimits = limits
	w.mu.Unlock()

	w.logger.Info("forwarding rate limits updated", "limits", limits)
	w.triggerReconcile()
}

// Reload forces one config rewrite even when its content is unchanged, so
// Vector's --watch-config reload re-reads the credential file.
func (w *Watcher) Reload() {
	w.mu.Lock()
	w.forceWrite = true
	w.mu.Unlock()

	w.triggerReconcile()
}

// snapshotCfg returns a copy of the K8s config under the lock, so reconciles
// observe a consistent view even while the control-plane setters mutate it.
func (w *Watcher) snapshotCfg() vector.K8sConfig {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.cfg.K8sCfg
}

// ---------------------------------------------------------------------------
// Reconciliation
// ---------------------------------------------------------------------------

func (w *Watcher) reconcileLoop(ctx context.Context) {
	var debounce, recheck <-chan time.Time

	if w.snapshotCfg().Slurm.Enabled {
		ticker := time.NewTicker(slurmctldRecheckInterval)
		defer ticker.Stop()

		recheck = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.reconcileCh:
			debounce = time.After(reconcileDebounce)
		case <-debounce:
			debounce = nil
			w.reconcile(ctx)
		case <-recheck:
			w.reconcile(ctx)
		}
	}
}

func (w *Watcher) reconcile(ctx context.Context) {
	cfg := w.snapshotCfg()
	pods := w.classifyPods(ctx, cfg)
	cmData := w.readConfigMapData()

	out, err := vector.GenerateK8s(pods, cmData, cfg)
	if err != nil {
		w.logger.Error("generating vector config failed", "error", err)

		return
	}

	// CMKv2 CP: refresh the uid->tenant map; if it changed, rewrite the config to fire --watch-config.
	hash := sha256.Sum256(out)
	mapChanged := false
	var newMapHash [sha256.Size]byte
	if cfg.CMKv2CPEnabled {
		mapChanged, newMapHash = w.reconcileUIDMap(ctx)
	}

	// Consume the forced rewrite before the write. A Reload during the write sets
	// the flag again and triggers its own reconcile.
	w.mu.Lock()
	unchanged := hash == w.lastHash && !mapChanged
	forceWrite := w.forceWrite
	w.forceWrite = false
	w.mu.Unlock()

	if unchanged && !forceWrite {
		return
	}

	if err := vector.WriteConfigFile(w.cfg.ConfigPath, out); err != nil {
		w.mu.Lock()
		w.forceWrite = forceWrite
		w.mu.Unlock()

		w.logger.Error("writing vector config failed", "error", err)
		w.triggerReconcile()

		return
	}

	// Advance the hashes only after a successful write, so a failed write retries.
	w.mu.Lock()
	w.lastHash = hash
	if mapChanged {
		w.lastMapHash = newMapHash
	}
	w.mu.Unlock()

	w.logger.Info("vector config updated", "pods", len(pods), "path", w.cfg.ConfigPath)
}

func (w *Watcher) classifyPods(ctx context.Context, cfg vector.K8sConfig) []vector.ClassifiedPod {
	var classified []vector.ClassifiedPod

	defaultPort := cfg.CustomMetricsDefaultPort
	defaultPath := cfg.CustomMetricsDefaultPath

	for _, obj := range w.podInformer.GetStore().List() {
		pod, ok := obj.(*corev1.Pod)
		if !ok {
			continue
		}

		if cp, relevant := ClassifyPod(pod, defaultPort, defaultPath); relevant && w.shouldScrape(ctx, cp, cfg) {
			classified = append(classified, cp)
		}
	}

	return classified
}

// shouldScrape reports whether a classified pod is scraped. Only a slurmctld pod is checked: a
// standby, or a pod that does not answer, is not scraped this cycle.
func (w *Watcher) shouldScrape(ctx context.Context, pod vector.ClassifiedPod, cfg vector.K8sConfig) bool {
	if pod.Type != vector.PodTypeSlurm || !cfg.Slurm.Enabled {
		return true
	}

	active, err := w.slurmctldActive(ctx, pod.IP, cfg.Slurm.Port)
	if err != nil {
		w.logger.Warn("slurmctld readiness check failed; not scraping it this cycle",
			"pod", pod.Name, "ip", pod.IP, "error", err)

		return false
	}

	if !active {
		w.logger.Debug("skipping standby slurmctld", "pod", pod.Name, "ip", pod.IP)
	}

	return active
}

func (w *Watcher) readConfigMapData() map[string]string {
	if w.cmInformer == nil { // CP cell mode: no custom-metrics informer
		return nil
	}

	for _, obj := range w.cmInformer.GetStore().List() {
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok {
			continue
		}

		return cm.Data
	}

	return nil
}

func (w *Watcher) writeBaseConfig() error {
	out, err := vector.GenerateK8s(nil, nil, w.snapshotCfg())
	if err != nil {
		return fmt.Errorf("generating base config: %w", err)
	}

	w.mu.Lock()
	w.lastHash = sha256.Sum256(out)
	w.mu.Unlock()

	if err := vector.WriteConfigFile(w.cfg.ConfigPath, out); err != nil {
		return fmt.Errorf("writing base config: %w", err)
	}

	return nil
}

// loadExistingConfigHash checks whether a config file already exists on disk.
func (w *Watcher) loadExistingConfigHash() bool {
	data, err := os.ReadFile(w.cfg.ConfigPath)
	if err != nil {
		return false
	}

	w.mu.Lock()
	w.lastHash = sha256.Sum256(data)
	w.mu.Unlock()

	return true
}
