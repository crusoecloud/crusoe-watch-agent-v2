package vector

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func testK8sConfig() K8sConfig {
	return K8sConfig{
		DCGM: ExporterConfig{
			Enabled:        true,
			Port:           9400,
			Paths:          []string{"/metrics"},
			ScrapeInterval: 30,
		},
		AMD: ExporterConfig{
			Enabled:        true,
			Port:           5000,
			Paths:          []string{"/metrics"},
			ScrapeInterval: 60,
		},
		KSM: ExporterConfig{
			Enabled:        true,
			Port:           8080,
			Paths:          []string{"/metrics"},
			ScrapeInterval: 60,
		},
		KSMTelemetry: ExporterConfig{
			Enabled:        true,
			Port:           8081,
			Paths:          []string{"/metrics"},
			ScrapeInterval: 60,
		},
		Slurm: ExporterConfig{
			Enabled:        false,
			Port:           6817,
			Paths:          []string{"/metrics/jobs", "/metrics/jobs-users-accts", "/metrics/nodes", "/metrics/partitions", "/metrics/scheduler"},
			ScrapeInterval: 60,
		},
		CME: ExporterConfig{
			Enabled:        true,
			Port:           9500,
			Paths:          []string{"/metrics"},
			ScrapeInterval: 60,
		},
		CustomMetricsEnabled:       true,
		CustomMetricsDefaultPort:   9100,
		CustomMetricsDefaultPath:   "/metrics",
		CustomMetricsDefaultScrape: 30,
		LogsEnabled:                true,
		OperatorLogNamespaces:      []string{"nvidia-gpu-operator", "gpu-operator"},
		SinkEndpoint:               "https://cms-monitoring.example.com",
		NodeLabels: NodeLabels{
			VMID:         "test-vm-id",
			NodepoolID:   "test-nodepool-id",
			InstanceType: "test-instance-type",
			Hostname:     "test-node",
		},
	}
}

func testNodeLabels() NodeLabels {
	return NodeLabels{
		VMID:         "test-vm-id",
		NodepoolID:   "test-nodepool-id",
		InstanceType: "test-instance-type",
		Hostname:     "test-node",
	}
}

func buildAndParse(t *testing.T, pods []ClassifiedPod, cmData map[string]string, cfg K8sConfig) map[string]any {
	t.Helper()
	baseCfg := GenerateK8sBase(cfg)
	ApplyK8s(baseCfg, pods, cmData, cfg)
	// Round-trip through YAML to normalize types ([]string → []any, etc.)
	out, err := yaml.Marshal(baseCfg)
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, yaml.Unmarshal(out, &result))
	return result
}

func getSources(cfg map[string]any) map[string]any {
	return cfg["sources"].(map[string]any)
}

func getTransforms(cfg map[string]any) map[string]any {
	return cfg["transforms"].(map[string]any)
}

func getSinks(cfg map[string]any) map[string]any {
	return cfg["sinks"].(map[string]any)
}

// ---------------------------------------------------------------------------
// DCGM
// ---------------------------------------------------------------------------

func TestApplyDCGM(t *testing.T) {
	pods := []ClassifiedPod{{Name: "dcgm-1", IP: "10.0.0.1", Type: PodTypeDCGM}}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	sources := getSources(cfg)
	assert.Contains(t, sources, "dcgm_exporter_scrape")
	src := sources["dcgm_exporter_scrape"].(map[string]any)
	assert.Equal(t, "prometheus_scrape", src["type"])

	eps := src["endpoints"].([]any)
	assert.Len(t, eps, 1)
	assert.Equal(t, "http://10.0.0.1:9400/metrics", eps[0])

	// DCGM reaches enrich_node_metrics through its job tagger, not directly.
	transforms := getTransforms(cfg)
	jobTransform := transforms["tag_dcgm_job"].(map[string]any)
	assert.Equal(t, []any{"dcgm_exporter_scrape"}, jobTransform["inputs"])
	assert.Contains(t, jobTransform["source"], `.tags.job = "nvidia-dcgm-exporter"`)

	nodeTransform := transforms["enrich_node_metrics"].(map[string]any)
	inputs := nodeTransform["inputs"].([]any)
	assert.Contains(t, inputs, "tag_dcgm_job")
	assert.NotContains(t, inputs, "dcgm_exporter_scrape")
}

func TestApplyDCGMDisabled(t *testing.T) {
	pods := []ClassifiedPod{{Name: "dcgm-1", IP: "10.0.0.1", Type: PodTypeDCGM}}
	k := testK8sConfig()
	k.DCGM.Enabled = false
	cfg := buildAndParse(t, pods, nil, k)

	assert.NotContains(t, getSources(cfg), "dcgm_exporter_scrape")
}

func TestK8s_InternalMetricsVersionLabel(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())

	// The version rides on Vector's internal metrics (incl. build_info) as a
	// tag. K8s uses chart_version, never agent_version.
	src := getTransforms(cfg)["add_internal_labels"].(map[string]any)["source"].(string)
	assert.Contains(t, src, `.tags.vm_id = "${VM_ID}"`)
	assert.Contains(t, src, `.tags.chart_version = "${AGENT_VERSION}"`)
	assert.NotContains(t, src, "agent_version")
}

func TestApplyDCGMNoPod(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())
	assert.NotContains(t, getSources(cfg), "dcgm_exporter_scrape")
}

// ---------------------------------------------------------------------------
// AMD
// ---------------------------------------------------------------------------

func TestApplyAMD(t *testing.T) {
	pods := []ClassifiedPod{{Name: "amd-1", IP: "10.0.0.2", Type: PodTypeAMD}}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	sources := getSources(cfg)
	assert.Contains(t, sources, "amd_exporter_scrape")
	src := sources["amd_exporter_scrape"].(map[string]any)
	eps := src["endpoints"].([]any)
	assert.Equal(t, "http://10.0.0.2:5000/metrics", eps[0])

	// Filter transform exists.
	transforms := getTransforms(cfg)
	assert.Contains(t, transforms, "amd_allowed_filter")
	filter := transforms["amd_allowed_filter"].(map[string]any)
	assert.Equal(t, "filter", filter["type"])

	// The filter feeds the job tagger, which is what enrich_node_metrics reads.
	jobTransform := transforms["tag_amd_job"].(map[string]any)
	assert.Equal(t, []any{"amd_allowed_filter"}, jobTransform["inputs"])
	assert.Contains(t, jobTransform["source"], `.tags.job = "amd-device-metrics-exporter"`)

	nodeTransform := transforms["enrich_node_metrics"].(map[string]any)
	inputs := nodeTransform["inputs"].([]any)
	assert.Contains(t, inputs, "tag_amd_job")
	assert.NotContains(t, inputs, "amd_allowed_filter")
}

// ---------------------------------------------------------------------------
// KSM
// ---------------------------------------------------------------------------

func TestApplyKSM(t *testing.T) {
	pods := []ClassifiedPod{{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM}}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	sources := getSources(cfg)
	assert.Contains(t, sources, "kube_state_metrics_scrape")

	transforms := getTransforms(cfg)
	assert.Contains(t, transforms, "enrich_kube_state_metrics")
	xform := transforms["enrich_kube_state_metrics"].(map[string]any)
	assert.Equal(t, "remap", xform["type"])
	assert.Contains(t, xform["source"], "kube-state-metrics")

	assert.Contains(t, xform["source"], `.tags.service = "CMK"`)
	assert.Contains(t, xform["source"], `.tags.job = "kube-state-metrics"`)
	// KSM stays customer-visible.
	assert.NotContains(t, xform["source"], "internal_only")

	sinks := getSinks(cfg)
	assert.Contains(t, sinks, "kube_state_metrics_sink")
	sink := sinks["kube_state_metrics_sink"].(map[string]any)
	assert.Equal(t, "prometheus_remote_write", sink["type"])
	assert.Contains(t, sink["endpoint"].(string), "/cluster")
}

// KSM's telemetry port rides the same pod as the resource metrics but scrapes a
// second port and lands under its own job.
func TestApplyKSMTelemetry(t *testing.T) {
	pods := []ClassifiedPod{{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM}}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	src := getSources(cfg)["kube_state_metrics_telemetry_scrape"].(map[string]any)
	assert.Equal(t, []any{"http://10.0.0.3:8081/metrics"}, src["endpoints"])

	xform := getTransforms(cfg)["enrich_kube_state_metrics_telemetry"].(map[string]any)
	assert.Contains(t, xform["source"], `.tags.job = "kube-state-metrics-telemetry"`)
	assert.Contains(t, xform["source"], `.tags.service = "CMK"`)

	sink := getSinks(cfg)["kube_state_metrics_telemetry_sink"].(map[string]any)
	assert.Equal(t, []any{"enrich_kube_state_metrics_telemetry"}, sink["inputs"])
	assert.Contains(t, sink["endpoint"].(string), "/cluster")
}

func TestApplyKSMTelemetryDisabled(t *testing.T) {
	pods := []ClassifiedPod{{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM}}
	k := testK8sConfig()
	k.KSMTelemetry.Enabled = false
	cfg := buildAndParse(t, pods, nil, k)

	assert.NotContains(t, getSources(cfg), "kube_state_metrics_telemetry_scrape")
	assert.Contains(t, getSources(cfg), "kube_state_metrics_scrape")
}

// ---------------------------------------------------------------------------
// Slurm
// ---------------------------------------------------------------------------

func TestApplySlurmDisabledByDefault(t *testing.T) {
	pods := []ClassifiedPod{{Name: "slurm-1", IP: "10.0.0.4", Type: PodTypeSlurm}}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	assert.NotContains(t, getSources(cfg), "slurm_metrics_scrape")
}

func TestApplySlurmEnabled(t *testing.T) {
	pods := []ClassifiedPod{{Name: "slurm-1", IP: "10.0.0.4", Type: PodTypeSlurm}}
	k := testK8sConfig()
	k.Slurm.Enabled = true
	cfg := buildAndParse(t, pods, nil, k)

	sources := getSources(cfg)
	assert.Contains(t, sources, "slurm_metrics_scrape")
	src := sources["slurm_metrics_scrape"].(map[string]any)
	eps := src["endpoints"].([]any)
	assert.Len(t, eps, 5, "slurm has 5 scrape paths")

	sinks := getSinks(cfg)
	assert.Contains(t, sinks, "slurm_metrics_sink")
}

// ---------------------------------------------------------------------------
// CME
// ---------------------------------------------------------------------------

func TestApplyCME(t *testing.T) {
	pods := []ClassifiedPod{{Name: "cme-1", IP: "10.0.0.5", Type: PodTypeCME}}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	sources := getSources(cfg)
	assert.Contains(t, sources, "crusoe_metrics_exporter_scrape")

	transforms := getTransforms(cfg)
	assert.Contains(t, transforms, "enrich_crusoe_metrics_exporter")
	xform := transforms["enrich_crusoe_metrics_exporter"].(map[string]any)
	assert.Contains(t, xform["source"], "vm_custom_infra")
	assert.Contains(t, xform["source"], `.tags.vm_id = "${VM_ID}"`)

	sinks := getSinks(cfg)
	assert.Contains(t, sinks, "crusoe_metrics_exporter_sink")
	sink := sinks["crusoe_metrics_exporter_sink"].(map[string]any)
	assert.Contains(t, sink["endpoint"].(string), "/ingest")
}

// ---------------------------------------------------------------------------
// Custom metrics
// ---------------------------------------------------------------------------

func TestApplyCustomMetrics(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "svc-x-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", DeploymentName: "svc"},
		{Name: "svc-y-2", IP: "10.2.0.2", Type: PodTypeCustom, Port: 9200, Path: "/m", DeploymentName: "svc"},
	}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	sources := getSources(cfg)
	assert.Contains(t, sources, "svc_x_1_scrape")
	assert.Contains(t, sources, "svc_y_2_scrape")

	transforms := getTransforms(cfg)
	assert.Contains(t, transforms, "svc_x_1_transform")
	xform := transforms["svc_x_1_transform"].(map[string]any)
	assert.Equal(t, true, xform["drop_on_abort"])
	assert.Contains(t, xform["source"], `.tags.vm_id = "${VM_ID}"`)

	sinks := getSinks(cfg)
	assert.Contains(t, sinks, "svc_x_1_sink")
	assert.Contains(t, sinks, "svc_y_2_sink")
}

func TestApplyCustomMetricsWithAllowlist(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "svc-x-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", DeploymentName: "svc"},
	}
	cmData := map[string]string{
		"custom-metrics-config.yaml": "svc:\n  scrape_interval_secs: 15\n  allowlist:\n    - foo_total\n    - bar_total\n",
	}
	cfg := buildAndParse(t, pods, cmData, testK8sConfig())

	sources := getSources(cfg)
	src := sources["svc_x_1_scrape"].(map[string]any)
	assert.Equal(t, 15, src["scrape_interval_secs"])

	transforms := getTransforms(cfg)
	xform := transforms["svc_x_1_transform"].(map[string]any)
	source := xform["source"].(string)
	assert.Contains(t, source, "foo_total")
	assert.Contains(t, source, "allowed_metrics")
}

func TestApplyCustomMetricsWithAppID(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "managed-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", AppID: "my-app"},
	}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	sinks := getSinks(cfg)
	sink := sinks["managed_1_sink"].(map[string]any)
	assert.Contains(t, sink["endpoint"].(string), "/custom/my-app")

	transforms := getTransforms(cfg)
	xform := transforms["managed_1_transform"].(map[string]any)
	assert.Contains(t, xform["source"], "custom_internal")
	assert.Contains(t, xform["source"], "my-app")
}

func TestApplyCustomMetricsDisabled(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "svc-x-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics"},
	}
	k := testK8sConfig()
	k.CustomMetricsEnabled = false
	cfg := buildAndParse(t, pods, nil, k)

	assert.NotContains(t, getSources(cfg), "svc_x_1_scrape")
}

// ---------------------------------------------------------------------------
// Logs
// ---------------------------------------------------------------------------

func TestApplyLogs(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())

	sources := getSources(cfg)
	assert.Contains(t, sources, "journald_logs")
	assert.Contains(t, sources, "vector_internal_logs")
	assert.Contains(t, sources, "cwa_manager_logs")
	assert.Contains(t, sources, "report_runner_logs")
	assert.Contains(t, sources, "cwa_updater_logs")

	cwaLogs := sources["cwa_manager_logs"].(map[string]any)
	assert.Equal(t, "kubernetes_logs", cwaLogs["type"])
	runnerLogs := sources["report_runner_logs"].(map[string]any)
	assert.Equal(t, "kubernetes_logs", runnerLogs["type"])
	assert.Contains(t, runnerLogs["include_paths_glob_patterns"].([]any), "/var/log/pods/*/report-runner/*.log")
	updaterLogs := sources["cwa_updater_logs"].(map[string]any)
	assert.Equal(t, "kubernetes_logs", updaterLogs["type"])
	assert.Contains(t, updaterLogs["include_paths_glob_patterns"].([]any), "/var/log/pods/*/cwa-updater/*.log")

	transforms := getTransforms(cfg)
	assert.Contains(t, transforms, "filter_journald_noise")
	assert.Contains(t, transforms, "parse_journald_logs")
	assert.Contains(t, transforms, "parse_internal_logs")
	assert.Contains(t, transforms, "parse_cwa_manager_logs")
	assert.Contains(t, transforms, "parse_report_runner_logs")
	assert.Contains(t, transforms, "parse_cwa_updater_logs")
	assert.Contains(t, transforms, "enrich_logs")

	// Enrich logs converges six parsers (journald + internal + cwa-manager +
	// report-runner + cwa-updater + operator).
	enrich := transforms["enrich_logs"].(map[string]any)
	inputs := enrich["inputs"].([]any)
	assert.Len(t, inputs, 6)
	assert.Contains(t, inputs, "parse_cwa_manager_logs")
	assert.Contains(t, inputs, "parse_report_runner_logs")
	assert.Contains(t, inputs, "parse_cwa_updater_logs")
	assert.Contains(t, inputs, "parse_operator_logs")

	sinks := getSinks(cfg)
	assert.Contains(t, sinks, "crusoe_ingest")
	sink := sinks["crusoe_ingest"].(map[string]any)
	assert.Equal(t, "http", sink["type"])
	assert.Contains(t, sink["uri"].(string), "/logs/ingest")
}

func TestK8sLogsEnvelopeContract(t *testing.T) {
	// Standardized envelope: raw event under payload, identity under crusoe,
	// _msg/_time/level/log_source at the top level. Scratch (._*) never ships.
	cfg := buildAndParse(t, nil, nil, testK8sConfig())
	transforms := getTransforms(cfg)

	enrich := transforms["enrich_logs"].(map[string]any)["source"].(string)
	assert.Contains(t, enrich, ".payload = raw")
	assert.Contains(t, enrich, `.crusoe_watch_version = "v${AGENT_VERSION}"`)
	assert.NotContains(t, enrich, `"crusoe_agent_version"`)
	assert.NotContains(t, enrich, `"chart_version"`)
	assert.NotContains(t, enrich, `.crusoe =`)
	assert.NotContains(t, enrich, "cluster_id")
	assert.Contains(t, enrich, ".log_source = cwa_log_source")
	assert.NotContains(t, enrich, ".crusoe.log_source")
	assert.NotContains(t, enrich, "._payload")
	assert.NotContains(t, enrich, "._crusoe")
	// Scratch is pulled out before wrapping, so it never lands in payload.
	assert.Contains(t, enrich, "cwa_level = del(.level)")
	assert.Contains(t, enrich, "cwa_log_source = del(.log_source)")
	// No flattening of agent metadata to the top level.
	assert.NotContains(t, enrich, `.agent = "crusoe-watch-agent"`)
	assert.NotContains(t, enrich, ".host = get_hostname")
	assert.Contains(t, enrich, "._msg = parsed_msg")
	assert.Contains(t, enrich, "._msg = .payload.message")
	assert.Contains(t, enrich, "._time = parsed_time")

	journald := transforms["parse_journald_logs"].(map[string]any)["source"].(string)
	// Drop-nothing: must not delete the raw message/timestamp.
	assert.NotContains(t, journald, "del(.message)")
	assert.NotContains(t, journald, "del(.timestamp)")
	assert.Contains(t, journald, `.log_source = "journald"`)
	assert.Contains(t, journald, `.level = "info"`)
	assert.Contains(t, journald, ".level = string!(parsed_klog.level)")

	cwaManager := transforms["parse_cwa_manager_logs"].(map[string]any)["source"].(string)
	assert.Contains(t, cwaManager, `.log_source = "cwa-manager"`)
	assert.Contains(t, cwaManager, ".level = downcase(string!(parsed.level))")
	assert.NotContains(t, cwaManager, "del(.message)")
	assert.NotContains(t, cwaManager, "del(.timestamp)")

	// report-runner and cwa-updater use the same logfmt body. Parsers differ only in log_source.
	reportRunner := transforms["parse_report_runner_logs"].(map[string]any)["source"].(string)
	assert.Contains(t, reportRunner, `.log_source = "cwa-report-runner"`)
	assert.Contains(t, reportRunner, ".level = downcase(string!(parsed.level))")
	assert.NotContains(t, reportRunner, "parse_regex(msg,")

	cwaUpdater := transforms["parse_cwa_updater_logs"].(map[string]any)["source"].(string)
	assert.Contains(t, cwaUpdater, `.log_source = "cwa-updater"`)
	assert.Contains(t, cwaUpdater, ".level = downcase(string!(parsed.level))")
	assert.NotContains(t, cwaUpdater, "parse_regex(msg,")

	internal := transforms["parse_internal_logs"].(map[string]any)["source"].(string)
	assert.Contains(t, internal, `.log_source = "crusoe-watch-agent"`)
}

func TestK8sLogsSinkUserAgent(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())
	sinks := getSinks(cfg)

	sink := sinks["crusoe_ingest"].(map[string]any)
	headers := sink["request"].(map[string]any)["headers"].(map[string]any)
	assert.Equal(t, "CrusoeWatchAgent/CMK-${AGENT_VERSION}", headers["User-Agent"])
	assert.Equal(t, cmkNodeSourceIDWant, headers["X-Crusoe-Source-Id"])
}

const cmkNodeSourceIDWant = "cms:cwa-v2:cmk/${CRUSOE_CLUSTER_ID:-unknown}:node/${VM_ID:-unknown}"

func TestK8sMetricsSinkHeaders(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())
	sinks := getSinks(cfg)

	sink := sinks["cms_gateway_node_metrics"].(map[string]any)
	headers := sink["request"].(map[string]any)["headers"].(map[string]any)
	assert.Equal(t, "${VM_ID:-unknown}", headers["X-Crusoe-Vm-Id"])
	assert.Equal(t, cmkNodeSourceIDWant, headers["X-Crusoe-Source-Id"])
	assert.Equal(t, "CrusoeWatchAgent/CMK-${AGENT_VERSION}", headers["User-Agent"])
}

// Every remote-write sink carries the node source id unless it belongs to a managed app pod.
func TestK8sAllMetricsSinksSendSourceID(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())

	checked := 0
	for name, raw := range getSinks(cfg) {
		sink := raw.(map[string]any)
		if sink["type"] != "prometheus_remote_write" {
			continue
		}
		headers := sink["request"].(map[string]any)["headers"].(map[string]any)
		assert.Equal(t, cmkNodeSourceIDWant, headers["X-Crusoe-Source-Id"], "sink %s", name)
		checked++
	}
	assert.Positive(t, checked)
}

// A crusoe.ai/app_id pod sends as an app; other pods keep the node source id. The app pod is
// listed first so a shallow-copied sink template would leak its header into the second sink.
func TestApplyCustomMetricsManagedPodSendsAppSourceID(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "managed-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", AppID: "demo_abc123"},
		{Name: "svc-x-1", IP: "10.2.0.2", Type: PodTypeCustom, Port: 9100, Path: "/metrics"},
	}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())
	sinks := getSinks(cfg)

	headersOf := func(name string) map[string]any {
		return sinks[name].(map[string]any)["request"].(map[string]any)["headers"].(map[string]any)
	}
	assert.Equal(t, "cms:cwa-v2:app/demo_abc123:cmk/${CRUSOE_CLUSTER_ID:-unknown}",
		headersOf("managed_1_sink")["X-Crusoe-Source-Id"])
	assert.Equal(t, cmkNodeSourceIDWant, headersOf("svc_x_1_sink")["X-Crusoe-Source-Id"])
}

func TestCopyMapIsDeep(t *testing.T) {
	src := map[string]any{"request": map[string]any{"headers": map[string]any{"a": "1"}}}
	dst := copyMap(src)
	dst["request"].(map[string]any)["headers"].(map[string]any)["a"] = "2"
	assert.Equal(t, "1", src["request"].(map[string]any)["headers"].(map[string]any)["a"])
}

func TestApplyOperatorLogs(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())

	source := getSources(cfg)["operator_kubernetes_logs"].(map[string]any)
	assert.Equal(t, "kubernetes_logs", source["type"])
	// The Deployment-only selector plus the per-namespace globs are exact: no
	// DaemonSet log file is ever opened, so no filter transform is needed.
	assert.Equal(t, "pod-template-hash", source["extra_label_selector"])
	assert.Equal(t, "end", source["read_from"])
	assert.Equal(t, []any{
		"/var/log/pods/nvidia-gpu-operator_*/*/*.log",
		"/var/log/pods/gpu-operator_*/*/*.log",
	}, source["include_paths_glob_patterns"])

	parse := getTransforms(cfg)["parse_operator_logs"].(map[string]any)
	assert.Equal(t, []any{"operator_kubernetes_logs"}, parse["inputs"])
	// The parser must set the fields enrich_logs lifts out of the envelope.
	src := parse["source"].(string)
	for _, field := range []string{".log_source", "._msg", "._time", ".level"} {
		assert.Containsf(t, src, field, "operator parser must set %s", field)
	}
}

func TestApplyOperatorLogsNoNamespaces(t *testing.T) {
	k := testK8sConfig()
	k.OperatorLogNamespaces = nil
	cfg := buildAndParse(t, nil, nil, k)

	assert.NotContains(t, getSources(cfg), "operator_kubernetes_logs")
	assert.NotContains(t, getTransforms(cfg), "parse_operator_logs")
	// The rest of the log pipeline is unaffected.
	assert.Contains(t, getSources(cfg), "journald_logs")
	assert.Len(t, getTransforms(cfg)["enrich_logs"].(map[string]any)["inputs"].([]any), 5)
}

func TestApplyLogsDisabled(t *testing.T) {
	k := testK8sConfig()
	k.LogsEnabled = false
	cfg := buildAndParse(t, nil, nil, k)

	assert.NotContains(t, getSources(cfg), "journald_logs")
	assert.NotContains(t, getSinks(cfg), "crusoe_ingest")
}

// ---------------------------------------------------------------------------
// Node metrics transform
// ---------------------------------------------------------------------------

func TestNodeMetricsTransformHasNodeLabels(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())

	transforms := getTransforms(cfg)
	nodeTransform := transforms["enrich_node_metrics"].(map[string]any)
	source := nodeTransform["source"].(string)
	assert.Contains(t, source, `.tags.vm_id = "${VM_ID}"`)
	assert.Contains(t, source, "test-nodepool-id")
	assert.Contains(t, source, "test-instance-type")
	assert.Contains(t, source, "test-node")
	assert.Contains(t, source, "node-metrics")
}

// ---------------------------------------------------------------------------
// CMK label parity (service, job)
// ---------------------------------------------------------------------------

// Everything CMK emits carries service="CMK"; job is the vmagent scrape job
// name, so only pipelines vmagent would scrape itself get one.
func TestCMKServiceLabelOnEveryPipeline(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM},
		{Name: "slurm-1", IP: "10.0.0.4", Type: PodTypeSlurm},
		{Name: "cme-1", IP: "10.0.0.5", Type: PodTypeCME},
	}
	k := testK8sConfig()
	k.Slurm.Enabled = true
	transforms := getTransforms(buildAndParse(t, pods, nil, k))

	for _, name := range []string{
		"enrich_node_metrics",
		"add_internal_labels",
		"enrich_kube_state_metrics",
		"enrich_slurm_metrics",
		"enrich_crusoe_metrics_exporter",
	} {
		assert.Contains(t, transforms[name].(map[string]any)["source"], `.tags.service = "CMK"`, name)
	}

	// KSM is the only cluster pipeline vmagent also scrapes.
	for _, name := range []string{"enrich_node_metrics", "enrich_slurm_metrics", "enrich_crusoe_metrics_exporter"} {
		assert.NotContains(t, transforms[name].(map[string]any)["source"], ".tags.job", name)
	}
}

func componentPods() []ClassifiedPod {
	return []ClassifiedPod{
		{
			Name: "cilium-66v7b", IP: "10.0.0.6", Type: PodTypeComponent, Port: 9962, Path: "/metrics",
			Job: "kubernetes-pods", ScrapeInterval: 150,
			ScrapeLabels: map[string]string{"pod": "cilium-66v7b", "namespace": "kube-system", "k8s_app": "cilium"},
		},
		{
			Name: "platform-connectors-4dzzd", IP: "10.0.0.7", Type: PodTypeComponent, Port: 2112, Path: "/metrics",
			Job: "nvsentinel-platform-connector", ScrapeInterval: 30,
			ScrapeLabels: map[string]string{"pod": "platform-connectors-4dzzd", "node": "test-node"},
		},
	}
}

func TestApplyComponents(t *testing.T) {
	cfg := buildAndParse(t, componentPods(), nil, testK8sConfig())

	src := getSources(cfg)["component_cilium_66v7b_scrape"].(map[string]any)
	assert.Equal(t, []any{"http://10.0.0.6:9962/metrics"}, src["endpoints"])
	assert.Equal(t, 150, src["scrape_interval_secs"])
	assert.Equal(t, "instance", src["instance_tag"])

	source := getTransforms(cfg)["component_cilium_66v7b_transform"].(map[string]any)["source"].(string)
	assert.Contains(t, source, `.tags.crusoe_resource = "cmk"`)
	assert.Contains(t, source, `.tags.internal_only = "true"`)
	assert.Contains(t, source, `.tags.project_id = "${CRUSOE_PROJECT_ID}"`)
	assert.Contains(t, source, `.tags.k8s_app = "cilium"`)
	// Target labels win over scraped ones, as in a Prometheus scrape.
	assert.Contains(t, source, `if exists(.tags.namespace) { .tags.exported_namespace = del(.tags.namespace) }`)
	assert.Contains(t, source, `.tags.job = "kubernetes-pods"`)
	assert.Contains(t, source, `.tags.service = "CMK"`)

	platform := getTransforms(cfg)["component_platform_connectors_4dzzd_transform"].(map[string]any)["source"]
	assert.Contains(t, platform, `.tags.job = "nvsentinel-platform-connector"`)
	assert.NotContains(t, platform, ".tags.namespace")

	sink := getSinks(cfg)["cluster_components_sink"].(map[string]any)
	assert.ElementsMatch(t,
		[]any{"component_cilium_66v7b_transform", "component_platform_connectors_4dzzd_transform"}, sink["inputs"])
	assert.Contains(t, sink["endpoint"].(string), "/cluster")
	assert.Equal(t, "cri:cmk/${CRUSOE_CLUSTER_ID}", sink["tenant_id"])
}

func kubeletTestConfig() K8sConfig {
	k := testK8sConfig()
	k.KubeletMetrics = ExporterConfig{Enabled: true, Port: 10250, Paths: []string{"/metrics"}, ScrapeInterval: 150}
	k.Cadvisor = ExporterConfig{Enabled: true, Port: 10250, Paths: []string{"/metrics/cadvisor"}, ScrapeInterval: 300}
	k.NodeLabels.ScrapeLabels = map[string]string{
		"kubernetes_io_hostname":                 "test-node",
		"cell_display_name":                      "example-cell",
		"feature_node_kubernetes_io_memory_numa": "true",
	}

	return k
}

// kubelet /metrics keeps only a subset of the node labels, as cAdvisor does.
func TestApplyKubeletMetrics(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, kubeletTestConfig())

	src := getSources(cfg)["kubelet_metrics_scrape"].(map[string]any)
	assert.Equal(t, []any{"https://${HOST_IP}:10250/metrics"}, src["endpoints"])
	assert.Equal(t, 150, src["scrape_interval_secs"])
	assert.Equal(t, map[string]any{"strategy": "bearer", "token": "${KUBELET_TOKEN}"}, src["auth"])

	source := getTransforms(cfg)["enrich_kubelet_metrics"].(map[string]any)["source"]
	assert.Contains(t, source, `.tags.kubernetes_io_hostname = "test-node"`)
	assert.Contains(t, source, `.tags.cell_display_name = "example-cell"`)
	assert.NotContains(t, source, "feature_node_kubernetes_io")
	assert.Contains(t, source, `.tags.instance = "test-node"`)
	assert.Contains(t, source, `.tags.job = "kubernetes-nodes"`)
	assert.Contains(t, source, `.tags.internal_only = "true"`)

	sink := getSinks(cfg)["kubelet_metrics_sink"].(map[string]any)
	assert.Equal(t, []any{"enrich_kubelet_metrics"}, sink["inputs"])
	assert.Contains(t, sink["endpoint"].(string), "/cluster")
}

// cAdvisor keeps the same subset of the node labels.
func TestApplyCadvisor(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, kubeletTestConfig())

	src := getSources(cfg)["kubelet_cadvisor_scrape"].(map[string]any)
	assert.Equal(t, []any{"https://${HOST_IP}:10250/metrics/cadvisor"}, src["endpoints"])
	assert.Equal(t, 300, src["scrape_interval_secs"])

	source := getTransforms(cfg)["enrich_kubelet_cadvisor"].(map[string]any)["source"]
	assert.Contains(t, source, `.tags.kubernetes_io_hostname = "test-node"`)
	assert.Contains(t, source, `.tags.cell_display_name = "example-cell"`)
	assert.NotContains(t, source, "feature_node_kubernetes_io")
	assert.Contains(t, source, `.tags.job = "kubernetes-nodes-cadvisor"`)

	sink := getSinks(cfg)["kubelet_cadvisor_sink"].(map[string]any)
	assert.Equal(t, []any{"enrich_kubelet_cadvisor"}, sink["inputs"])
}

// The fallback config is written before the node labels are read.
func TestApplyKubeletWaitsForNodeLabels(t *testing.T) {
	k := kubeletTestConfig()
	k.NodeLabels = NodeLabels{}
	cfg := buildAndParse(t, nil, nil, k)

	assert.NotContains(t, getSources(cfg), "kubelet_metrics_scrape")
	assert.NotContains(t, getSources(cfg), "kubelet_cadvisor_scrape")
}

func TestApplyKubeletDisabled(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())

	assert.NotContains(t, getSources(cfg), "kubelet_metrics_scrape")
	assert.NotContains(t, getSources(cfg), "kubelet_cadvisor_scrape")
}

// Custom metrics come from user pods, which may already carry job/service, so
// the scrape-owned value wins and the pod's own moves to exported_<tag>.
func TestCustomMetricsFollowScrapeLabelCollisionRules(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "svc-x-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", DeploymentName: "svc"},
		{Name: "managed-1", IP: "10.2.0.2", Type: PodTypeCustom, Port: 9100, Path: "/metrics", AppID: "my-app"},
	}
	transforms := getTransforms(buildAndParse(t, pods, nil, testK8sConfig()))

	for _, name := range []string{"svc_x_1_transform", "managed_1_transform"} {
		source := transforms[name].(map[string]any)["source"].(string)
		assert.Contains(t, source, `if exists(.tags.job) { .tags.exported_job = del(.tags.job) }`, name)
		assert.Contains(t, source, `.tags.job = "kubernetes-pods"`, name)
		assert.Contains(t, source, `if exists(.tags.service) { .tags.exported_service = del(.tags.service) }`, name)
		assert.Contains(t, source, `.tags.service = "CMK"`, name)
	}
}

// ---------------------------------------------------------------------------
// Base config sink endpoint
// ---------------------------------------------------------------------------

func TestNodeMetricsSinkEndpointSet(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())
	sinks := getSinks(cfg)
	sink := sinks["cms_gateway_node_metrics"].(map[string]any)
	assert.Equal(t, "https://cms-monitoring.example.com/ingest", sink["endpoint"])
}

func TestK8sEndpointOverrides(t *testing.T) {
	pods := []ClassifiedPod{{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM}}
	k := testK8sConfig()
	k.LogsEndpoint = "https://logs.example.com"
	k.MetricsEndpoint = "https://metrics.example.com"
	cfg := buildAndParse(t, pods, nil, k)

	// Control-plane overrides win over SinkEndpoint, per sink kind: every
	// metrics-derived endpoint uses the metrics base, logs use the logs base.
	sinks := getSinks(cfg)
	nodeMetrics := sinks["cms_gateway_node_metrics"].(map[string]any)
	assert.Equal(t, "https://metrics.example.com/ingest", nodeMetrics["endpoint"])
	ksm := sinks["kube_state_metrics_sink"].(map[string]any)
	assert.Equal(t, "https://metrics.example.com/cluster", ksm["endpoint"])
	logs := sinks["crusoe_ingest"].(map[string]any)
	assert.Equal(t, "https://logs.example.com/logs/ingest", logs["uri"])
}

func TestK8sEndpointOverride_PartialFallsBackToSinkEndpoint(t *testing.T) {
	k := testK8sConfig()
	k.LogsEndpoint = "https://logs.example.com"
	cfg := buildAndParse(t, nil, nil, k)

	sinks := getSinks(cfg)
	logs := sinks["crusoe_ingest"].(map[string]any)
	assert.Equal(t, "https://logs.example.com/logs/ingest", logs["uri"])
	nodeMetrics := sinks["cms_gateway_node_metrics"].(map[string]any)
	assert.Equal(t, "https://cms-monitoring.example.com/ingest", nodeMetrics["endpoint"])
}

func TestNodeMetricsSinkProxyWhenEnabled(t *testing.T) {
	k := testK8sConfig()
	k.Proxy = ProxyConfig{Enabled: true, HTTP: "http://proxy:8080"}
	cfg := buildAndParse(t, nil, nil, k)

	sinks := getSinks(cfg)
	sink := sinks["cms_gateway_node_metrics"].(map[string]any)
	assert.Contains(t, sink, "proxy")

	// h2 must be stripped from ALPN when routing through the proxy.
	tls := sink["tls"].(map[string]any)
	assert.Equal(t, []any{"http/1.1"}, tls["alpn_protocols"])
}

// ---------------------------------------------------------------------------
// Full pipeline (DCGM + KSM + custom + logs)
// ---------------------------------------------------------------------------

func TestFullK8sPipeline(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "dcgm-1", IP: "10.0.0.1", Type: PodTypeDCGM},
		{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM},
		{Name: "svc-x-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", DeploymentName: "svc"},
	}
	cfg := buildAndParse(t, pods, nil, testK8sConfig())

	// Verify we can marshal the whole thing without error.
	_, err := yaml.Marshal(cfg)
	require.NoError(t, err)

	sources := getSources(cfg)
	assert.Contains(t, sources, "dcgm_exporter_scrape")
	assert.Contains(t, sources, "kube_state_metrics_scrape")
	assert.Contains(t, sources, "svc_x_1_scrape")
	assert.Contains(t, sources, "journald_logs")

	sinks := getSinks(cfg)
	assert.Contains(t, sinks, "kube_state_metrics_sink")
	assert.Contains(t, sinks, "svc_x_1_sink")
	assert.Contains(t, sinks, "crusoe_ingest")
	assert.Contains(t, sinks, "cms_gateway_node_metrics")
}

func TestApplyK8sIngestionBlocked(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "dcgm-1", IP: "10.0.0.1", Type: PodTypeDCGM},
		{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM},
		{Name: "svc-x-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", DeploymentName: "svc"},
	}
	k8sCfg := testK8sConfig()
	k8sCfg.IngestionBlocked = true
	cfg := buildAndParse(t, pods, nil, k8sCfg)

	// Only the local internal-metrics exporter survives a block — static,
	// per-pod, and log sinks are all stripped.
	sinks := getSinks(cfg)
	assert.Len(t, sinks, 1)
	assert.Contains(t, sinks, "internal_metrics_exporter")

	// Sources and transforms keep running; only forwarding stops.
	sources := getSources(cfg)
	assert.Contains(t, sources, "host_metrics")
	assert.Contains(t, sources, "journald_logs")
	assert.Contains(t, sources, "dcgm_exporter_scrape")
	assert.Contains(t, sources, "kube_state_metrics_scrape")
	assert.Contains(t, sources, "svc_x_1_scrape")
}

func TestApplyK8sRateLimit(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM},
	}
	k8sCfg := testK8sConfig()
	k8sCfg.RateLimits = map[string]int{RateLimitAll: 100}
	cfg := buildAndParse(t, pods, nil, k8sCfg)

	sinks := getSinks(cfg)

	// The RateLimitAll default caps every external forwarding sink — static, cluster, and log.
	for _, name := range []string{"cms_gateway_node_metrics", "kube_state_metrics_sink", "crusoe_ingest"} {
		req := sinks[name].(map[string]any)["request"].(map[string]any)
		assert.Equal(t, 100, req["rate_limit_num"], name)
		assert.Equal(t, 60, req["rate_limit_duration_secs"], name)
	}

	// The local internal-metrics exporter has no request block and is untouched.
	assert.NotContains(t, sinks["internal_metrics_exporter"].(map[string]any), "request")
}

func TestApplyK8sRateLimitPerSink(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM},
	}
	k8sCfg := testK8sConfig()
	k8sCfg.RateLimits = map[string]int{"kube_state_metrics_sink": 25}
	cfg := buildAndParse(t, pods, nil, k8sCfg)

	sinks := getSinks(cfg)

	// Only the named sink is capped; the node-metrics sink is left unlimited.
	assert.Equal(t, 25, sinks["kube_state_metrics_sink"].(map[string]any)["request"].(map[string]any)["rate_limit_num"])
	assert.NotContains(t, sinks["cms_gateway_node_metrics"].(map[string]any)["request"].(map[string]any), "rate_limit_num")
}

// ---------------------------------------------------------------------------
// SanitizeName
// ---------------------------------------------------------------------------

func TestSanitizeName(t *testing.T) {
	assert.Equal(t, "pod_name_with_weird__chars", SanitizeName("pod.name/with:weird- chars"))
	assert.Equal(t, "ABC123__", SanitizeName("ABC123_-"))
}

// ---------------------------------------------------------------------------
// ExporterConfig.BuildEndpoints
// ---------------------------------------------------------------------------

func TestBuildEndpoints(t *testing.T) {
	ec := ExporterConfig{Port: 8080, Paths: []string{"/a", "/b"}}
	eps := ec.BuildEndpoints("10.0.0.1")
	assert.Equal(t, []string{"http://10.0.0.1:8080/a", "http://10.0.0.1:8080/b"}, eps)
}

// A non-identifier would close the generated statement and append arbitrary VRL.
func TestBuildCustomMetricsLabelVRL_RejectsNonIdentifiers(t *testing.T) {
	const payload = "evil)\n.tags.stolen = get_env_var!(\"CRUSOE_MONITORING_TOKEN\")\ndel(.tags.x"

	cfg := map[string]any{
		// Rejected: payload, '#', '"', '-', leading digit, empty.
		"dropLabels": []any{"ok_label", payload, "has#hash", "has\"quote", "has-dash", "9leading", ""},
		"addLabels": []any{
			map[string]any{"good_key": "v1"},
			map[string]any{"bad)key": "v2"},
			map[string]any{"nl\nkey": "v3"},
		},
	}

	lines := buildCustomMetricsLabelVRL(cfg)
	got := strings.Join(lines, "\n")

	// Valid identifiers survive.
	assert.Contains(t, got, "del(.tags.ok_label)")
	assert.Contains(t, got, `.tags.good_key = "v1"`)

	// No injected text reaches the program.
	assert.NotContains(t, got, "get_env_var")
	assert.NotContains(t, got, "stolen")
	assert.NotContains(t, got, "has#hash")
	assert.NotContains(t, got, "bad)key")
	assert.NotContains(t, got, "nl\nkey")

	// The two valid statements plus the counter, and nothing else.
	assert.Len(t, lines, 3)
	assert.Contains(t, got, "# 8 label identifier(s) rejected")
}

// The rejection must hold through the ConfigMap parsing path, not just the builder.
func TestApplyCustomMetricsRejectsInjectedLabel(t *testing.T) {
	pods := []ClassifiedPod{
		{Name: "svc-x-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", DeploymentName: "svc"},
	}
	cmData := map[string]string{
		"custom-metrics-config.yaml": "svc:\n  dropLabels:\n    - ok_label\n    - \"bad) abort\"\n",
	}
	cfg := buildAndParse(t, pods, cmData, testK8sConfig())

	source := getTransforms(cfg)["svc_x_1_transform"].(map[string]any)["source"].(string)
	assert.Contains(t, source, "del(.tags.ok_label)")
	assert.NotContains(t, source, "bad)")
	assert.Contains(t, source, "1 label identifier(s) rejected")
}

// Node labels reach a VRL string position and are not agent-authored.
func TestBuildNodeMetricsTransformVRLQuotesLabels(t *testing.T) {
	vrl := buildNodeMetricsTransformVRL(NodeLabels{
		NodepoolID: `np"1`,
		Hostname:   "node\n.tags.x = \"y\"",
		PodID:      `p"1`,
	})

	assert.Contains(t, vrl, `.tags.nodepool = "np\"1"`)
	assert.Contains(t, vrl, `.tags.node = "node\n.tags.x = \"y\""`)
	assert.Contains(t, vrl, `if "p\"1" != "" { .tags.pod_id = "p\"1" }`)

	// The agent's own placeholders still interpolate.
	assert.Contains(t, vrl, `.tags.vm_id = "${VM_ID}"`)
}

// K8s sinks authenticate with the file-backed credential, never a literal or an
// environment variable.
func TestK8sCredentialIsAFileSecret(t *testing.T) {
	cfg := buildAndParse(t, nil, nil, testK8sConfig())

	secret := cfg["secret"].(map[string]any)
	backend := secret[credentialBackend].(map[string]any)
	assert.Equal(t, "directory", backend["type"])
	assert.Equal(t, credentialSecretsPath, backend["path"])
	assert.Equal(t, true, backend["remove_trailing_whitespace"])

	sinks := getSinks(cfg)
	assert.Equal(t, credentialRef, sinks["crusoe_ingest"].(map[string]any)["auth"].(map[string]any)["token"])
	assert.Equal(t, credentialRef,
		sinks["cms_gateway_node_metrics"].(map[string]any)["auth"].(map[string]any)["token"])
}

// A CP cell has no service account, so it gets no credential backend.
func TestK8sCPCellHasNoCredentialSecret(t *testing.T) {
	cfg := testK8sConfig()
	cfg.CMKv2CPEnabled = true

	parsed := buildAndParse(t, nil, nil, cfg)
	assert.NotContains(t, parsed, "secret")
}
