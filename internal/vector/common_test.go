package vector

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The wire format is a contract with ingress, so pin every agent's id as a literal.
func TestSourceIDValues(t *testing.T) {
	assert.Equal(t, "cms:cwa-v2:vm/${VM_ID:-unknown}", vmSourceID())
	assert.Equal(t, "cms:cwa-v2:cmk/${CRUSOE_CLUSTER_ID:-unknown}:node/${VM_ID:-unknown}", cmkNodeSourceID())
	assert.Equal(t, "cms:cwa-v2:cmk-v2-cp/${CRUSOE_CELL:-unknown}", cmkv2CPSourceID())
	assert.Equal(t, "cms:cwa-v2:app/demo_abc123:cmk/${CRUSOE_CLUSTER_ID:-unknown}", cmkAppSourceID("demo_abc123"))
}

// localSinkTypes are sink types that never leave the host, so they carry no source id. Any other
// type is treated as outbound, so a new network sink must send a source id without a test change.
var localSinkTypes = map[string]bool{"file": true, "prometheus_exporter": true}

// placeholderRE matches a Vector env-var placeholder.
var placeholderRE = regexp.MustCompile(`\$\{[^}]*\}`)

// Every outbound sink in every config variant sends one of the source ids that variant may use,
// and every placeholder in it has a ":-" default so an unset
// variable can't empty a part. A sink with no header, or another agent's id, fails.
func TestEveryOutboundSinkSendsSourceID(t *testing.T) {
	const appID = "demo_abc123"

	type variant struct {
		cfg map[string]any
		ids []string
	}

	variants := map[string]variant{}
	for _, gpu := range []GPUType{GPUNone, GPUNvidia, GPUAMD} {
		for _, cme := range []bool{false, true} {
			variants[fmt.Sprintf("vm gpu=%v cme=%v", gpu, cme)] = variant{
				cfg: parsedVM(t, VMConfig{GPUType: gpu, EnableCME: cme}),
				ids: []string{vmSourceID()},
			}
		}
	}

	k8sCfg := kubeletTestConfig()
	k8sCfg.Slurm.Enabled = true
	k8sPods := append(componentPods(),
		ClassifiedPod{Name: "dcgm-1", IP: "10.0.0.1", Type: PodTypeDCGM},
		ClassifiedPod{Name: "amd-1", IP: "10.0.0.2", Type: PodTypeAMD},
		ClassifiedPod{Name: "ksm-1", IP: "10.0.0.3", Type: PodTypeKSM},
		ClassifiedPod{Name: "slurm-1", IP: "10.0.0.4", Type: PodTypeSlurm},
		ClassifiedPod{Name: "cme-1", IP: "10.0.0.5", Type: PodTypeCME},
		ClassifiedPod{Name: "managed-1", IP: "10.2.0.1", Type: PodTypeCustom, Port: 9100, Path: "/metrics", AppID: appID},
		ClassifiedPod{Name: "svc-x-1", IP: "10.2.0.2", Type: PodTypeCustom, Port: 9100, Path: "/metrics"},
	)
	variants["k8s"] = variant{
		cfg: buildAndParse(t, k8sPods, nil, k8sCfg),
		ids: []string{cmkNodeSourceID(), cmkAppSourceID(appID)},
	}
	variants["k8s cmkv2 cp"] = variant{
		cfg: renderCP(t, cpTestConfig()),
		ids: []string{cmkv2CPSourceID()},
	}

	for name, v := range variants {
		outbound := 0
		for sinkName, raw := range getSinks(v.cfg) {
			sink, ok := raw.(map[string]any)
			require.True(t, ok, "%s: sink %s", name, sinkName)
			if localSinkTypes[fmt.Sprint(sink["type"])] {
				continue
			}
			outbound++

			request, _ := sink["request"].(map[string]any)
			headers, _ := request["headers"].(map[string]any)
			id, _ := headers[sourceIDHeader].(string)
			assert.Contains(t, v.ids, id, "%s: sink %s (%v)", name, sinkName, sink["type"])
			for _, ph := range placeholderRE.FindAllString(id, -1) {
				assert.Contains(t, ph, ":-", "%s: sink %s: %s has no default", name, sinkName, ph)
			}
		}
		assert.Positive(t, outbound, "%s: no outbound sinks checked", name)
	}
}
