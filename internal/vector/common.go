package vector

// Shared constants, source/transform/sink builders, and utilities used by
// both VM and K8s Vector config generators.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// configDirPerm is the mode for created Vector config directories.
const configDirPerm = 0o750

// WriteConfigFile atomically writes a generated Vector config to path via a
// temp file + rename, so Vector's --watch-config never observes a partially
// written file. Used by the K8s watcher and the VM config.apply handler.
func WriteConfigFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, configDirPerm); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".vector-config-*.yaml")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}

	tmpPath := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)

		return fmt.Errorf("writing temp file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)

		return fmt.Errorf("closing temp file: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)

		return fmt.Errorf("renaming config: %w", err)
	}

	return nil
}

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

const (
	scrapeIntervalSecs    = 60
	scrapeTimeoutSecs     = 50
	logBatchMaxBytes      = 100000
	metricBatchMaxBytes   = 500000
	requestTimeoutSecs    = 15
	diskBufferMaxSize     = 268435488 // 256 MiB
	rateLimitDurationSecs = 60        // window: rate_limit_num is requests per minute
)

// X-Crusoe-Source-Id identifies which agent sent a request to ingress.
const (
	sourceIDHeader = "X-Crusoe-Source-Id"
	sourceIDPrefix = "cms:cwa-v2"
)

// Source-id values: Vector env-var placeholders, resolved by Vector per node. Each defaults to
// "unknown", which Vector also substitutes for an empty variable, so a part the agent has but
// can't read keeps its place in the id instead of disappearing.
const (
	srcVMID      = "${VM_ID:-unknown}"
	srcClusterID = "${CRUSOE_CLUSTER_ID:-unknown}"
	srcCell      = "${CRUSOE_CELL:-unknown}"
)

// idPart is one <kind>/<value> segment of a source id, e.g. {"cmk", "<cluster-id>"}.
type idPart struct{ kind, value string }

// sourceID joins parts in order onto sourceIDPrefix.
func sourceID(parts ...idPart) string {
	segs := make([]string, len(parts))
	for i, p := range parts {
		segs[i] = p.kind + "/" + p.value
	}

	return sourceIDPrefix + ":" + strings.Join(segs, ":")
}

// vmSourceID is the source id for the VM agent.
func vmSourceID() string { return sourceID(idPart{"vm", srcVMID}) }

// cmkNodeSourceID is the source id for the CMK node agent.
func cmkNodeSourceID() string {
	return sourceID(idPart{"cmk", srcClusterID}, idPart{"node", srcVMID})
}

// cmkv2CPSourceID is the source id for the CMKv2 control-plane agent.
func cmkv2CPSourceID() string {
	return sourceID(idPart{"cmk-v2-cp", srcCell})
}

// cmkAppSourceID is the source id for a managed custom-metrics pod (crusoe.ai/app_id).
func cmkAppSourceID(appID string) string {
	return sourceID(idPart{"app", appID}, idPart{"cmk", srcClusterID})
}

// ---------------------------------------------------------------------------
// Base config
// ---------------------------------------------------------------------------

// defaultBaseConfig returns a minimal base config with data_dir and api block.
func defaultBaseConfig(dataDir string) map[string]any {
	return map[string]any{
		"data_dir": dataDir,
		"api": map[string]any{
			"enabled": true,
			"address": "127.0.0.1:8686",
		},
	}
}

// ensureMap returns the map at baseCfg[key], creating it if absent.
func ensureMap(baseCfg map[string]any, key string) map[string]any {
	if m, ok := baseCfg[key].(map[string]any); ok {
		return m
	}
	m := map[string]any{}
	baseCfg[key] = m

	return m
}

// ---------------------------------------------------------------------------
// Source builders
// ---------------------------------------------------------------------------

func hostMetricsSource() map[string]any {
	return map[string]any{
		"type":       "host_metrics",
		"collectors": []string{"cpu", "disk", "host", "memory", "network", "process"},
		"network": map[string]any{
			"devices": map[string]any{
				"excludes": []string{"lo*"},
				"includes": []string{"ens*", "enp*"},
			},
		},
		"process": map[string]any{
			"processes": map[string]any{
				"includes": []string{"vector"},
			},
		},
		"scrape_interval_secs": scrapeIntervalSecs,
	}
}

func internalMetricsSource() map[string]any {
	return map[string]any{
		"type":                 "internal_metrics",
		"scrape_interval_secs": scrapeIntervalSecs,
	}
}

// ---------------------------------------------------------------------------
// Transform helpers
// ---------------------------------------------------------------------------

func remapTransform(inputs []string, source string) map[string]any {
	return map[string]any{
		"type":   "remap",
		"inputs": inputs,
		"source": source,
	}
}

func filterTransform(inputs []string, condition string) map[string]any {
	return map[string]any{
		"type":      "filter",
		"inputs":    inputs,
		"condition": condition,
	}
}

func wireIntoTransform(transforms map[string]any, transformName, inputName string) {
	transform, exists := transforms[transformName].(map[string]any)
	if !exists {
		return
	}
	var inputs []string
	if existing, ok := transform["inputs"].([]string); ok {
		inputs = existing
	}
	for _, name := range inputs {
		if name == inputName {
			return
		}
	}
	transform["inputs"] = append(inputs, inputName)
}

// ---------------------------------------------------------------------------
// Sink helpers
// ---------------------------------------------------------------------------

// internalMetricsExporterSinkName is the one sink that survives an ingestion block.
const internalMetricsExporterSinkName = "internal_metrics_exporter"

// removeExternalSinks deletes every sink except the local internal-metrics exporter.
func removeExternalSinks(sinks map[string]any) {
	for name := range sinks {
		if name != internalMetricsExporterSinkName {
			delete(sinks, name)
		}
	}
}

// RateLimitAll is the sink key in a rate-limit map that sets the default cap for every sink.
const RateLimitAll = "*"

// applyRateLimit caps forwarding sinks at the requests-per-minute given in limits (sink name → cap).
func applyRateLimit(sinks map[string]any, limits map[string]int) {
	if len(limits) == 0 {
		return
	}

	for name, sink := range sinks {
		rate, ok := limits[name]
		if !ok {
			rate = limits[RateLimitAll]
		}
		if rate <= 0 {
			continue
		}

		s, isMap := sink.(map[string]any)
		if !isMap {
			continue
		}

		req, hasRequest := s["request"].(map[string]any)
		if !hasRequest {
			continue
		}

		req["rate_limit_num"] = rate
		req["rate_limit_duration_secs"] = rateLimitDurationSecs
	}
}

const (
	internalMetricsLocalBind  = "127.0.0.1:9598"
	internalMetricsScrapeBind = "0.0.0.0:9598"
)

// internalMetricsExporterSink exposes Vector's internal metrics on port 9598 at address.
func internalMetricsExporterSink(address string) map[string]any {
	return map[string]any{
		"type":    "prometheus_exporter",
		"inputs":  []string{"internal_metrics"},
		"address": address,
	}
}

func diskBufferConfig() map[string]any {
	return map[string]any{
		"type":      "disk",
		"max_size":  diskBufferMaxSize,
		"when_full": "block",
	}
}

// k8sLogSourceOpts are the per-source fields for buildLogSource; the two selectors are optional.
type k8sLogSourceOpts struct {
	globs                  []string
	readFrom               string
	labelSelector          string // extra_label_selector (pod-level)
	namespaceLabelSelector string // extra_namespace_label_selector
}

// buildLogSource builds a kubernetes_logs source with the given globs/read_from and optional selectors.
func buildLogSource(opts k8sLogSourceOpts) map[string]any {
	source := map[string]any{
		"type":                        "kubernetes_logs",
		"include_paths_glob_patterns": opts.globs,
		"read_from":                   opts.readFrom,
	}
	if opts.labelSelector != "" {
		source["extra_label_selector"] = opts.labelSelector
	}
	if opts.namespaceLabelSelector != "" {
		source["extra_namespace_label_selector"] = opts.namespaceLabelSelector
	}

	return source
}

// httpLogSinkOpts are the per-sink fields for buildHTTPLogSink; buffer/proxy are optional (nil = off).
type httpLogSinkOpts struct {
	inputs  []string
	uri     string
	token   string
	headers map[string]any
	tls     map[string]any
	buffer  map[string]any
	proxy   map[string]any
}

// buildHTTPLogSink builds an HTTP log sink with shared defaults, parameterized by the varying fields.
func buildHTTPLogSink(opts httpLogSinkOpts) map[string]any {
	sink := map[string]any{
		"type":        "http",
		"inputs":      opts.inputs,
		"uri":         opts.uri,
		"framing":     map[string]any{"method": "newline_delimited"},
		"compression": "snappy",
		"healthcheck": map[string]any{"enabled": false},
		"request": map[string]any{
			"headers":      opts.headers,
			"timeout_secs": requestTimeoutSecs,
		},
		"auth":     map[string]any{"strategy": "bearer", "token": opts.token},
		"encoding": map[string]any{"codec": "json"},
		"batch":    map[string]any{"max_bytes": logBatchMaxBytes},
		"tls":      opts.tls,
	}
	if opts.buffer != nil {
		sink["buffer"] = opts.buffer
	}
	if opts.proxy != nil {
		sink["proxy"] = opts.proxy
	}

	return sink
}

// tlsConfig returns the TLS settings for a sink. When the sink routes through a
// proxy, h2 is stripped from the ALPN list: the proxy terminates HTTP/1.1 and
// re-establishing h2 through it breaks the connection.
func tlsConfig(viaProxy bool) map[string]any {
	alpn := []string{"h2", "http/1.1"}
	if viaProxy {
		alpn = []string{"http/1.1"}
	}

	return map[string]any{
		"verify_certificate": true,
		"verify_hostname":    true,
		"alpn_protocols":     alpn,
	}
}
