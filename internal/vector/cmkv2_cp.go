// CMKv2 control-plane (CP) log collection for CWA 2.0 cell mode. Gated on cfg.CMKv2CPEnabled.
package vector

import "time"

const (
	cmkv2AuditSourceName       = "cmkv2_audit"
	cmkv2OperationalSourceName = "cmkv2_operational"
	cmkv2SummarizeTransform    = "cmkv2_summarize"
	cmkv2AttributeTransform    = "cmkv2_attribute"
	cmkv2TagOperationalName    = "cmkv2_tag_operational"
	// cmkv2ReadyTransform keeps attributed audit records. The name is load-bearing: the
	// CMLVectorCPLogsDroppedNoAttribution alert (vmetrics) is the discarded/received ratio of
	// component_id=~"cmkv2_ready|cmkv2_attribute", and a filter counts what it drops as discarded.
	// Audit and operational get separate filters so operational volume can't dilute that ratio.
	cmkv2ReadyTransform            = "cmkv2_ready"
	cmkv2ReadyOperationalTransform = "cmkv2_ready_operational"
	cmkv2DropsTransform            = "cmkv2_drops"
	cmkv2DropMetricTransform       = "cmkv2_drop_metric"
	cmkv2DropMetricRetentionSecs   = 86400
	cmkv2UIDMapTable               = "uid_map"
	cmkv2CMLSinkName               = "cmkv2_cml"

	// Local DLQ for unattributable records (see applyCMKv2DLQ).
	cmkv2DLQStampTransform       = "cmkv2_dlq_stamp"
	cmkv2DLQSinkName             = "cmkv2_dlq"
	cmkv2DLQReplaySourceName     = "cmkv2_dlq_replay"
	cmkv2DLQReattributeTransform = "cmkv2_dlq_reattribute"
	cmkv2DLQRequeueTransform     = "cmkv2_dlq_requeue"
	cmkv2DLQRecoveredTransform   = "cmkv2_dlq_recovered"
	cmkv2DLQRestoreTransform     = "cmkv2_dlq_restore"
	cmkv2DLQReplayMetricName     = "cmkv2_dlq_replay_metric"
	// cmkv2DLQTTLSecs bounds how long an entry is retried before it is counted as expired: 6h.
	// A string because it is spliced into the VRL source, itself a const.
	cmkv2DLQTTLSecs = "21600"
	// cmkv2DLQFileIdleSecs closes a DLQ file this long after its last write; CPDLQSettleAge must
	// exceed it plus the minute a file is named for, so cwa-manager never moves an open file.
	cmkv2DLQFileIdleSecs = 30
	// cmkv2DLQBufferEvents caps the DLQ sink's in-memory buffer; when full it drops the newest
	// entry instead of blocking, so a stuck DLQ can never backpressure the CP log pipeline.
	cmkv2DLQBufferEvents = 10000
	// cmkv2DLQMaxLineBytes is the replay source's line cap. An entry wraps a summarized audit
	// record, whose payload holds both the raw line (up to the audit source's 100 KiB default)
	// and its parse, so it outgrows the file source's 100 KiB default.
	cmkv2DLQMaxLineBytes = 1 << 20
	// cmkv2DLQRemoveAfterSecs deletes a replay file this long after Vector has read it to EOF.
	cmkv2DLQRemoveAfterSecs = 10

	// CPDLQDir is the hostPath the CP DLQ lives in, mounted at the same path in the vector and
	// cwa-manager containers. Vector writes entries to CPDLQPendingDir; cwa-manager moves settled
	// files to CPDLQReplayDir, where Vector reads them back, re-attributes and deletes them.
	CPDLQDir        = "/var/lib/cwa-cp-dlq"
	CPDLQPendingDir = CPDLQDir + "/pending"
	CPDLQReplayDir  = CPDLQDir + "/replay"
	// CPDLQFileGlob matches the DLQ files in either directory.
	CPDLQFileGlob = "*.ndjson"
	// CPDLQSettleAge is how long a pending file must be unmodified before cwa-manager replays it.
	CPDLQSettleAge = 2 * time.Minute

	// CPServiceClassSelector selects CMKv2 control-plane pods.
	CPServiceClassSelector = "policy.crusoe.ai/public-service-class=cmkv2-control-plane"
)

// cmlEndpoint returns the CML cross-tenant internal-ingest URL for CP logs.
func (c K8sConfig) cmlEndpoint() string {
	base := c.CMLEndpoint
	if base == "" {
		base = c.logsBase()
	}

	return base + "/internal/logs/ingest"
}

// applyCMKv2CP adds the CMKv2 CP log pipeline onto baseCfg. Gated on CMKv2CPEnabled.
func applyCMKv2CP(baseCfg map[string]any, cfg K8sConfig) {
	if !cfg.CMKv2CPEnabled {
		return
	}

	sources := ensureMap(baseCfg, "sources")
	transforms := ensureMap(baseCfg, "transforms")
	sinks := ensureMap(baseCfg, "sinks")
	tables := ensureMap(baseCfg, "enrichment_tables")

	// uid -> tenant enrichment table, written by cwa-manager and reloaded via --watch-config.
	tables[cmkv2UIDMapTable] = map[string]any{
		"type": "file",
		"file": map[string]any{
			"path":     "/etc/vector/uid_map.csv",
			"encoding": map[string]any{"type": "csv"},
		},
		"schema": map[string]any{
			"uid":        "string",
			"cluster_id": "string",
			"project_id": "string",
			"org_id":     "string",
		},
	}

	// Audit files in the CP pod's audit-logs emptyDir: legacy flat + path-encoded layouts.
	sources[cmkv2AuditSourceName] = map[string]any{
		"type": "file",
		"include": []string{
			"/var/lib/kubelet/pods/*/volumes/kubernetes.io~empty-dir/audit-logs/audit*.log",
			"/var/lib/kubelet/pods/*/volumes/kubernetes.io~empty-dir/audit-logs/*/*/audit*.log",
		},
		"read_from": "beginning",
	}

	// Operational: CP component stdout, scoped to tenant namespaces and the 5 CP containers.
	sources[cmkv2OperationalSourceName] = buildLogSource(k8sLogSourceOpts{
		namespaceLabelSelector: "crusoe.ai/cluster-id",
		globs: []string{
			"**/kube-apiserver/*.log",
			"**/etcd/*.log",
			"**/kube-controller-manager/*.log",
			"**/kube-scheduler/*.log",
			"**/konnectivity-server/*.log",
		},
		readFrom: "end",
	})

	// Audit summary: parse the audit JSON and build _msg (incl. objectRef.subresource).
	transforms[cmkv2SummarizeTransform] = remapTransform(
		[]string{cmkv2AuditSourceName}, vrlCMKv2AuditSummarize,
	)

	// Audit attribution (path-encoded + uid_map fallback). Operational is attributed separately.
	transforms[cmkv2AttributeTransform] = remapTransform(
		[]string{cmkv2SummarizeTransform}, vrlCMKv2Attribute,
	)

	// Operational: attribute from namespace labels + build _msg/log_source/level (no uid_map).
	transforms[cmkv2TagOperationalName] = remapTransform(
		[]string{cmkv2OperationalSourceName}, vrlCMKv2OperationalTag,
	)

	applyCMKv2DropAccounting(sources, transforms, sinks)
	applyCMKv2DLQ(sources, transforms, sinks)

	sinks[cmkv2CMLSinkName] = buildCMLSink(cfg)
}

// applyCMKv2DropAccounting splits the attribution transforms' output and makes the unattributable
// records visible. The attribution transforms tag an unattributable record with cmkv2_drop_reason
// instead of aborting it, so the cmkv2_ready filters pass the attributed records on to the sink
// and cmkv2_drops sends the rest to the per-reason counter and the local DLQ. Vector's internal
// metrics (component_discarded_events_total per transform) and the CP counters are exported.
func applyCMKv2DropAccounting(sources, transforms, sinks map[string]any) {
	transforms[cmkv2ReadyTransform] = filterTransform(
		[]string{cmkv2AttributeTransform}, vrlCMKv2Attributed,
	)
	transforms[cmkv2ReadyOperationalTransform] = filterTransform(
		[]string{cmkv2TagOperationalName}, vrlCMKv2Attributed,
	)
	transforms[cmkv2DropsTransform] = filterTransform(
		[]string{cmkv2AttributeTransform, cmkv2TagOperationalName}, vrlCMKv2Unattributed,
	)
	transforms[cmkv2DropMetricTransform] = cmkv2DropMetric()

	sources["internal_metrics"] = internalMetricsSource()
	exporter := internalMetricsExporterSink(internalMetricsScrapeBind)
	exporter["inputs"] = []string{"internal_metrics", cmkv2DropMetricTransform, cmkv2DLQReplayMetricName}
	// Drops are sparse (bursts while a new tenant pod boots), and the exporter expires a series not
	// updated within flush_period_secs (default 60s), so the CP counters would vanish between
	// bursts. Hold them for a day. internal_metrics re-emits every series each scrape, so this keeps
	// no extra internal series. suppress_timestamp: a log_to_metric counter carries the timestamp
	// of the last drop event and would freeze there between drops; let the scrape time stamp it.
	exporter["flush_period_secs"] = cmkv2DropMetricRetentionSecs
	exporter["suppress_timestamp"] = true
	sinks[internalMetricsExporterSinkName] = exporter
}

// cmkv2DropMetric counts the unattributable CP records entering the local DLQ, one increment per
// record, as cwa_cp_records_unattributed_total{reason, pipeline} on the internal metrics exporter.
func cmkv2DropMetric() map[string]any {
	return map[string]any{
		"type":   "log_to_metric",
		"inputs": []string{cmkv2DropsTransform},
		"metrics": []map[string]any{{
			"type":      "counter",
			"field":     "cmkv2_drop_reason",
			"name":      "cp_records_unattributed_total",
			"namespace": "cwa",
			"tags": map[string]any{
				"reason":   "{{ cmkv2_drop_reason }}",
				"pipeline": "{{ cmkv2_pipeline }}",
			},
		}},
	}
}

// applyCMKv2DLQ keeps unattributable records in a bounded local DLQ instead of dropping them, and
// replays them once they can be attributed. An unattributable record is almost always transient:
// its CP pod booted before cwa-manager put its UID in uid_map, or before its namespace got the
// crusoe.ai/* labels. Forged records are not a concern here; tenant ids are validated server-side.
//
//	cmkv2_drops -> cmkv2_dlq_stamp -> cmkv2_dlq (file sink, CPDLQPendingDir)
//	cwa-manager moves settled files to CPDLQReplayDir and enforces the size cap
//	cmkv2_dlq_replay (file source) -> cmkv2_dlq_reattribute (current uid_map)
//	  recovered -> cmkv2_dlq_recovered -> cmkv2_dlq_restore -> cmkv2_cml
//	  requeued  -> cmkv2_dlq_requeue -> cmkv2_dlq (retried until cmkv2DLQTTLSecs)
//	  expired, corrupt -> counted by cmkv2_dlq_replay_metric, then discarded
//
// Recovered records bypass the cmkv2_ready filters, so they don't skew the attribution alert.
func applyCMKv2DLQ(sources, transforms, sinks map[string]any) {
	transforms[cmkv2DLQStampTransform] = remapTransform([]string{cmkv2DropsTransform}, vrlCMKv2DLQStamp)

	sinks[cmkv2DLQSinkName] = map[string]any{
		"type":              "file",
		"inputs":            []string{cmkv2DLQStampTransform, cmkv2DLQRequeueTransform},
		"path":              CPDLQPendingDir + "/%Y%m%dT%H%M.ndjson",
		"idle_timeout_secs": cmkv2DLQFileIdleSecs,
		"encoding":          map[string]any{"codec": "json"},
		"buffer": map[string]any{
			"type":       "memory",
			"max_events": cmkv2DLQBufferEvents,
			"when_full":  "drop_newest",
		},
	}

	sources[cmkv2DLQReplaySourceName] = map[string]any{
		"type":              "file",
		"include":           []string{CPDLQReplayDir + "/" + CPDLQFileGlob},
		"read_from":         "beginning",
		"remove_after_secs": cmkv2DLQRemoveAfterSecs,
		"max_line_bytes":    cmkv2DLQMaxLineBytes,
	}

	transforms[cmkv2DLQReattributeTransform] = remapTransform(
		[]string{cmkv2DLQReplaySourceName}, vrlCMKv2DLQReattribute,
	)
	transforms[cmkv2DLQRequeueTransform] = filterTransform(
		[]string{cmkv2DLQReattributeTransform}, vrlCMKv2DLQRequeued,
	)
	transforms[cmkv2DLQRecoveredTransform] = filterTransform(
		[]string{cmkv2DLQReattributeTransform}, vrlCMKv2DLQRecovered,
	)
	transforms[cmkv2DLQRestoreTransform] = remapTransform(
		[]string{cmkv2DLQRecoveredTransform}, vrlCMKv2DLQRestore,
	)
	transforms[cmkv2DLQReplayMetricName] = map[string]any{
		"type":   "log_to_metric",
		"inputs": []string{cmkv2DLQReattributeTransform},
		"metrics": []map[string]any{{
			"type":      "counter",
			"field":     "cmkv2_dlq_result",
			"name":      "cp_dlq_replayed_total",
			"namespace": "cwa",
			"tags": map[string]any{
				"result":   "{{ cmkv2_dlq_result }}",
				"pipeline": "{{ cmkv2_pipeline }}",
			},
		}},
	}
}

// buildCMLSink is the cross-tenant CP log sink to CML internal-ingest (dedicated CP writer token).
func buildCMLSink(cfg K8sConfig) map[string]any {
	opts := httpLogSinkOpts{
		inputs: []string{cmkv2ReadyTransform, cmkv2ReadyOperationalTransform, cmkv2DLQRestoreTransform},
		uri:    cfg.cmlEndpoint(),
		token:  "${CMKV2_CP_LOG_TOKEN}",
		headers: map[string]any{
			"X-Crusoe-CISv2-Cluster": "${CRUSOE_CELL:-unknown}",
			sourceIDHeader:           cmkv2CPSourceID(),
			"User-Agent":             "CrusoeWatchAgent/CMKv2-CP-${AGENT_VERSION}",
		},
		tls: tlsConfig(cfg.Proxy.Enabled),
		// Disk buffer so CP logs (incl. audit) survive a CML outage instead of dropping.
		buffer: diskBufferConfig(),
	}
	if cfg.Proxy.Enabled {
		opts.proxy = cfg.Proxy.toMap()
	}

	return buildHTTPLogSink(opts)
}
