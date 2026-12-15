package vector

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// cpTestConfig is a minimal cell-mode (CMKv2 CP) config.
func cpTestConfig() K8sConfig {
	return K8sConfig{
		CMKv2CPEnabled: true,
		CMLEndpoint:    "https://cms-monitoring.example.com",
		NodeLabels:     testNodeLabels(),
	}
}

// renderCP renders the CP-only pipeline and normalizes types via a YAML round-trip.
func renderCP(t *testing.T, cfg K8sConfig) map[string]any {
	t.Helper()
	baseCfg := GenerateK8sBase(cfg)
	out, err := yaml.Marshal(baseCfg)
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, yaml.Unmarshal(out, &result))
	return result
}

// TestCMKv2CP_AuditSourceMatchesLegacyAndPathEncoded: matches flat + path-encoded layouts, disjoint globs.
func TestCMKv2CP_AuditSourceMatchesLegacyAndPathEncoded(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())

	sources := getSources(cfg)
	require.Contains(t, sources, "cmkv2_audit")
	src := sources["cmkv2_audit"].(map[string]any)
	assert.Equal(t, "file", src["type"])

	includes, ok := src["include"].([]any)
	require.True(t, ok, "include must be a list")
	globs := make([]string, 0, len(includes))
	for _, g := range includes {
		globs = append(globs, g.(string))
	}

	const base = "/var/lib/kubelet/pods/*/volumes/kubernetes.io~empty-dir/audit-logs"
	assert.Contains(t, globs, base+"/audit*.log", "legacy flat audit files")
	assert.Contains(t, globs, base+"/*/*/audit*.log", "Delta A path-encoded audit files")
}

// TestCMKv2CP_AttributionPrefersPathThenUIDMap: path-encoded tenant wins, else uid_map, else tagged for drop.
func TestCMKv2CP_AttributionPrefersPathThenUIDMap(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())

	transforms := getTransforms(cfg)
	require.Contains(t, transforms, "cmkv2_attribute")
	xform := transforms["cmkv2_attribute"].(map[string]any)
	assert.Equal(t, "remap", xform["type"])

	vrl := xform["source"].(string)
	// Delta A: tenant parsed from the audit path (authoritative when present).
	assert.Contains(t, vrl, `/audit-logs/(?P<project>[^/]+)/(?P<cluster>[^/]+)/audit`)
	assert.Contains(t, vrl, ".crusoe_project_id = path_project")
	assert.Contains(t, vrl, ".crusoe_cluster_id = path_cluster")
	// Fallback to the pod-UID uid_map (legacy audit files + operational stdout).
	assert.Contains(t, vrl, `get_enrichment_table_record("uid_map"`)
	// Unattributable records are tagged with a per-reason drop tag, not aborted (an abort is uncounted).
	assert.NotContains(t, vrl, "abort")
	assert.Contains(t, vrl, `.cmkv2_drop_reason = "path_encoded_no_org"`)
	assert.Contains(t, vrl, `.cmkv2_drop_reason = "no_uid_map_match"`)
}

// TestCMKv2CP_AuditSummaryAddsSubresourceToMsg: summary folds objectRef.subresource into _msg.
func TestCMKv2CP_AuditSummaryAddsSubresourceToMsg(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())
	transforms := getTransforms(cfg)

	require.Contains(t, transforms, "cmkv2_summarize")
	sum := transforms["cmkv2_summarize"].(map[string]any)
	assert.Equal(t, "remap", sum["type"])

	sumInputs := make([]string, 0)
	for _, in := range sum["inputs"].([]any) {
		sumInputs = append(sumInputs, in.(string))
	}
	assert.Equal(t, []string{"cmkv2_audit"}, sumInputs, "summary runs on the audit source only")

	vrl := sum["source"].(string)
	assert.Contains(t, vrl, `.log_source = "k8s_audit"`)
	assert.Contains(t, vrl, `sub = string(parsed.objectRef.subresource)`)
	assert.Contains(t, vrl, `r = r + "/" + sub`) // subresource folded into resource
	assert.Contains(t, vrl, `._msg =`)

	// Attribution now consumes the summarized audit only (operational has its own transform).
	attr := transforms["cmkv2_attribute"].(map[string]any)
	attrInputs := make([]string, 0)
	for _, in := range attr["inputs"].([]any) {
		attrInputs = append(attrInputs, in.(string))
	}
	assert.Equal(t, []string{"cmkv2_summarize"}, attrInputs)
}

// TestCMKv2CP_OperationalTagBuildsMsgFromNamespaceLabels: ns-label attribution, per-component log_source, _msg.
func TestCMKv2CP_OperationalTagBuildsMsgFromNamespaceLabels(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())
	transforms := getTransforms(cfg)

	require.Contains(t, transforms, "cmkv2_tag_operational")
	op := transforms["cmkv2_tag_operational"].(map[string]any)
	assert.Equal(t, "remap", op["type"])

	opInputs := make([]string, 0)
	for _, in := range op["inputs"].([]any) {
		opInputs = append(opInputs, in.(string))
	}
	assert.Equal(t, []string{"cmkv2_operational"}, opInputs)

	vrl := op["source"].(string)
	assert.Contains(t, vrl, `.kubernetes.namespace_labels."crusoe.ai/cluster-id"`)
	assert.NotContains(t, vrl, "get_enrichment_table_record") // operational does NOT use the uid_map
	assert.Contains(t, vrl, `.log_source = "k8s_apiserver"`)
	assert.Contains(t, vrl, "._msg")
	assert.NotContains(t, vrl, "abort")
	assert.Contains(t, vrl, `.cmkv2_drop_reason = "missing_namespace_labels"`)
}

// stringList converts a YAML-decoded list to []string.
func stringList(t *testing.T, v any) []string {
	t.Helper()
	items, ok := v.([]any)
	require.True(t, ok, "expected a list, got %T", v)
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.(string))
	}
	return out
}

// TestCMKv2CP_DropsSplitCountedAndKeptOffTheSink: tagged records are filtered off the sink path and
// counted per reason; the sink gets the cmkv2_ready filters plus records recovered from the DLQ.
func TestCMKv2CP_DropsSplitCountedAndKeptOffTheSink(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())
	transforms := getTransforms(cfg)

	// The audit filter keeps the name the CMLVectorCPLogsDroppedNoAttribution alert matches, and
	// reads audit only so operational volume can't dilute the alert's discarded/received ratio.
	ready := transforms["cmkv2_ready"].(map[string]any)
	assert.Equal(t, "filter", ready["type"])
	assert.Equal(t, []string{"cmkv2_attribute"}, stringList(t, ready["inputs"]))
	assert.Equal(t, `!exists(.cmkv2_drop_reason)`, ready["condition"])

	readyOp := transforms["cmkv2_ready_operational"].(map[string]any)
	assert.Equal(t, "filter", readyOp["type"])
	assert.Equal(t, []string{"cmkv2_tag_operational"}, stringList(t, readyOp["inputs"]))
	assert.Equal(t, `!exists(.cmkv2_drop_reason)`, readyOp["condition"])

	drops := transforms["cmkv2_drops"].(map[string]any)
	assert.Equal(t, "filter", drops["type"])
	assert.ElementsMatch(t, []string{"cmkv2_attribute", "cmkv2_tag_operational"}, stringList(t, drops["inputs"]))
	assert.Equal(t, `exists(.cmkv2_drop_reason)`, drops["condition"])

	metric := transforms["cmkv2_drop_metric"].(map[string]any)
	assert.Equal(t, "log_to_metric", metric["type"])
	assert.Equal(t, []string{"cmkv2_drops"}, stringList(t, metric["inputs"]))
	defs := metric["metrics"].([]any)
	require.Len(t, defs, 1)
	def := defs[0].(map[string]any)
	assert.Equal(t, "counter", def["type"])
	assert.Equal(t, "cp_records_unattributed_total", def["name"])
	assert.Equal(t, "cwa", def["namespace"])
	assert.Equal(t, map[string]any{
		"reason":   "{{ cmkv2_drop_reason }}",
		"pipeline": "{{ cmkv2_pipeline }}",
	}, def["tags"])

	// Only attributed records reach CML: on first pass, or recovered from the DLQ.
	sink := getSinks(cfg)["cmkv2_cml"].(map[string]any)
	assert.ElementsMatch(t, []string{"cmkv2_ready", "cmkv2_ready_operational", "cmkv2_dlq_restore"},
		stringList(t, sink["inputs"]))

	// The CP counters are exported next to Vector's internal metrics (job=cwa-cp-vector scrapes them).
	exporter := getSinks(cfg)["internal_metrics_exporter"].(map[string]any)
	assert.ElementsMatch(t, []string{"internal_metrics", "cmkv2_drop_metric", "cmkv2_dlq_replay_metric"},
		stringList(t, exporter["inputs"]))
	// The sparse drop counter must not expire between bursts, nor freeze at the last drop's timestamp.
	assert.Equal(t, 86400, exporter["flush_period_secs"])
	assert.Equal(t, true, exporter["suppress_timestamp"])
}

// TestCMKv2CP_PipelineWiredEndToEnd: CP pipeline renders its sources, uid_map table, and sinks.
func TestCMKv2CP_PipelineWiredEndToEnd(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())

	assert.Contains(t, getSources(cfg), "cmkv2_operational")
	assert.Contains(t, getSinks(cfg), "cmkv2_cml")

	// Internal metrics are exposed so drops are visible (component_discarded_events_total).
	assert.Contains(t, getSources(cfg), "internal_metrics")
	assert.Contains(t, getSinks(cfg), "internal_metrics_exporter")

	cpExporter, ok := getSinks(cfg)["internal_metrics_exporter"].(map[string]any)
	require.True(t, ok, "internal_metrics_exporter sink must be present")
	assert.Equal(t, "0.0.0.0:9598", cpExporter["address"])

	tables, ok := cfg["enrichment_tables"].(map[string]any)
	require.True(t, ok, "enrichment_tables must be present")
	assert.Contains(t, tables, "uid_map")
}

// TestCMKv2CP_CMLSinkSendsIdentityHeaders: the CP sink identifies the cell agent to CML ingress.
func TestCMKv2CP_CMLSinkSendsIdentityHeaders(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())

	sink := getSinks(cfg)["cmkv2_cml"].(map[string]any)
	headers := sink["request"].(map[string]any)["headers"].(map[string]any)
	assert.Equal(t, "cms:cwa-v2:cmk-v2-cp/${CRUSOE_CELL:-unknown}", headers["X-Crusoe-Source-Id"])
	assert.Equal(t, "${CRUSOE_CELL:-unknown}", headers["X-Crusoe-CISv2-Cluster"])
	assert.Equal(t, "CrusoeWatchAgent/CMKv2-CP-${AGENT_VERSION}", headers["User-Agent"])
}

// TestCMKv2CP_DLQBoundedAndReplayed: unattributable records go to a non-blocking local DLQ under
// vector.CPDLQPendingDir and are read back from vector.CPDLQReplayDir for re-attribution.
func TestCMKv2CP_DLQBoundedAndReplayed(t *testing.T) {
	cfg := renderCP(t, cpTestConfig())
	transforms := getTransforms(cfg)
	sinks := getSinks(cfg)
	sources := getSources(cfg)

	stamp := transforms["cmkv2_dlq_stamp"].(map[string]any)
	assert.Equal(t, []string{"cmkv2_drops"}, stringList(t, stamp["inputs"]))

	dlq := sinks["cmkv2_dlq"].(map[string]any)
	assert.Equal(t, "file", dlq["type"])
	assert.ElementsMatch(t, []string{"cmkv2_dlq_stamp", "cmkv2_dlq_requeue"}, stringList(t, dlq["inputs"]))
	assert.Equal(t, CPDLQPendingDir+"/%Y%m%dT%H%M.ndjson", dlq["path"])
	// A full DLQ drops the newest entry: it must never backpressure the CP log pipeline.
	buffer := dlq["buffer"].(map[string]any)
	assert.Equal(t, "memory", buffer["type"])
	assert.Equal(t, "drop_newest", buffer["when_full"])
	// cwa-manager only moves a file settled past the sink's idle timeout plus its minute.
	assert.Less(t, time.Duration(dlq["idle_timeout_secs"].(int))*time.Second+time.Minute, CPDLQSettleAge)

	replay := sources["cmkv2_dlq_replay"].(map[string]any)
	assert.Equal(t, "file", replay["type"])
	assert.Equal(t, []string{CPDLQReplayDir + "/*.ndjson"}, stringList(t, replay["include"]))
	assert.Equal(t, "beginning", replay["read_from"])
	assert.NotZero(t, replay["remove_after_secs"], "replayed files are deleted once read")
	assert.Greater(t, replay["max_line_bytes"], 100<<10, "an entry wraps a summarized audit record")

	reattr := transforms["cmkv2_dlq_reattribute"].(map[string]any)
	assert.Equal(t, []string{"cmkv2_dlq_replay"}, stringList(t, reattr["inputs"]))
	assert.Contains(t, reattr["source"], `get_enrichment_table_record("uid_map"`)
	assert.Contains(t, reattr["source"], "21600", "6h TTL")

	for name, cond := range map[string]string{
		"cmkv2_dlq_requeue":   `.cmkv2_dlq_result == "requeued"`,
		"cmkv2_dlq_recovered": `.cmkv2_dlq_result == "recovered"`,
	} {
		filter := transforms[name].(map[string]any)
		assert.Equal(t, "filter", filter["type"], name)
		assert.Equal(t, []string{"cmkv2_dlq_reattribute"}, stringList(t, filter["inputs"]), name)
		assert.Equal(t, cond, filter["condition"], name)
	}
	restore := transforms["cmkv2_dlq_restore"].(map[string]any)
	assert.Equal(t, []string{"cmkv2_dlq_recovered"}, stringList(t, restore["inputs"]))

	metric := transforms["cmkv2_dlq_replay_metric"].(map[string]any)
	assert.Equal(t, "log_to_metric", metric["type"])
	def := metric["metrics"].([]any)[0].(map[string]any)
	assert.Equal(t, "cp_dlq_replayed_total", def["name"])
	assert.Equal(t, map[string]any{
		"result":   "{{ cmkv2_dlq_result }}",
		"pipeline": "{{ cmkv2_pipeline }}",
	}, def["tags"])
}
