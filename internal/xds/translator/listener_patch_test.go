// Copyright Envoy Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"fmt"
	"testing"

	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	tcpproxyv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/tcp_proxy/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/envoyproxy/gateway/internal/ir"
	"github.com/envoyproxy/gateway/internal/xds/types"
)

func listenerPatchFixture(t testing.TB) *listenerv3.Listener {
	t.Helper()
	config, err := anypb.New(&tcpproxyv3.TcpProxy{StatPrefix: "test", ClusterSpecifier: &tcpproxyv3.TcpProxy_Cluster{Cluster: "upstream"}})
	require.NoError(t, err)
	return &listenerv3.Listener{Name: "listener", FilterChains: []*listenerv3.FilterChain{
		{Name: "one", Filters: []*listenerv3.Filter{{Name: "envoy.filters.network.tcp_proxy", ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: config}}}},
		{Name: "two", Filters: []*listenerv3.Filter{{Name: "existing"}}},
	}}
}

func listenerPatchTable(t testing.TB, listener *listenerv3.Listener) *types.ResourceVersionTable {
	t.Helper()
	table := new(types.ResourceVersionTable)
	require.NoError(t, table.AddXdsResource(resourcev3.ListenerType, proto.Clone(listener).(*listenerv3.Listener)))
	return table
}

func listenerAdd(selector, path, value string) ir.JSONPatchOperation {
	return ir.JSONPatchOperation{Op: ir.JSONPatchOpAdd, JSONPath: &selector, Path: &path, Value: &apiextensionsv1.JSON{Raw: []byte(value)}}
}

func listenerPatchPolicy(name string, operations ...ir.JSONPatchOperation) *ir.EnvoyPatchPolicy {
	policy := &ir.EnvoyPatchPolicy{EnvoyPatchPolicyStatus: ir.EnvoyPatchPolicyStatus{Name: "policy", Status: &gwapiv1.PolicyStatus{Ancestors: []gwapiv1.PolicyAncestorStatus{{}}}}}
	for _, operation := range operations {
		policy.JSONPatches = append(policy.JSONPatches, &ir.JSONPatchConfig{Type: resourcev3.ListenerType, Name: name, Operation: operation})
	}
	return policy
}

func TestListenerPatchMatchesJSON(t *testing.T) {
	tcp := "filter_chains[?@.name == 'one'].filters[?@.name == 'envoy.filters.network.tcp_proxy']"
	chain := "filter_chains[?@.name == 'one']"
	rbac := func(name string) string {
		return fmt.Sprintf(`{
			"name": %q,
			"config_discovery": {
				"config_source": {"path_config_source": {"path": "/etc/envoy/ecds/%s.yaml"}},
				"default_config": {
					"@type": "type.googleapis.com/envoy.extensions.filters.network.rbac.v3.RBAC",
					"rules": {"action": "DENY"}
				},
				"type_urls": ["type.googleapis.com/envoy.extensions.filters.network.rbac.v3.RBAC"]
			}
		}`, name, name)
	}
	operations := []ir.JSONPatchOperation{
		listenerAdd(tcp, "typed_config/max_early_data_bytes", `8192`),
		listenerAdd(tcp, "typed_config/upstream_connect_mode", `"ON_DOWNSTREAM_DATA"`),
		listenerAdd(chain, "filters/0", rbac("rbac-first")),
		listenerAdd(chain, "filters/0", rbac("rbac-second")),
		listenerAdd(chain, "filters/-", `{"name":"last"}`),
	}
	fast := listenerPatchFixture(t)
	slowTable := listenerPatchTable(t, fast)
	slow := findXdsListener(slowTable, fast.Name)
	state := make(listenerPatchState)
	for i, operation := range operations {
		require.True(t, state.tryListenerPatch(fast, operation), "patch %d must use the fast path", i)
		policy := listenerPatchPolicy(slow.Name, operation)
		require.NoError(t, processJSONPatchesWithListenerPatches(t.Context(), slowTable, []*ir.EnvoyPatchPolicy{policy}, false))
		require.True(t, proto.Equal(slow, fast), "listeners differ after patch %d", i)
	}
}

func TestListenerPatchFallbackIsAtomic(t *testing.T) {
	chain := "filter_chains[?@.name == 'one']"
	tests := []struct {
		name      string
		setup     func(*listenerv3.Listener)
		operation ir.JSONPatchOperation
	}{
		{name: "invalid inserted filter", operation: listenerAdd(chain, "filters/0", `{"name":""}`)},
		{name: "null insertion", operation: listenerAdd(chain, "filters/0", `null`)},
		{name: "invalid Any field", operation: listenerAdd("filter_chains[?@.name == 'one'].filters[?@.name == 'envoy.filters.network.tcp_proxy']", "typed_config/upstream_connect_mode", `"NOT_A_MODE"`)},
		{name: "missing selector match", operation: listenerAdd("filter_chains[?@.name == 'missing']", "filters/0", `{"name":"new"}`)},
		{name: "duplicate selector match", setup: func(l *listenerv3.Listener) { l.FilterChains[1].Name = "one" }, operation: listenerAdd(chain, "filters/0", `{"name":"new"}`)},
		{name: "duplicate filter match", setup: func(l *listenerv3.Listener) {
			l.FilterChains[0].Filters = append(l.FilterChains[0].Filters, proto.Clone(l.FilterChains[0].Filters[0]).(*listenerv3.Filter))
		}, operation: listenerAdd("filter_chains[?@.name == 'one'].filters[?@.name == 'envoy.filters.network.tcp_proxy']", "typed_config/max_early_data_bytes", `8192`)},
		{name: "empty filters", setup: func(l *listenerv3.Listener) { l.FilterChains[0].Filters = nil }, operation: listenerAdd(chain, "filters/0", `{"name":"new"}`)},
		{name: "unsupported wildcard", operation: listenerAdd("filter_chains[*]", "filters/0", `{"name":"new"}`)},
		{name: "escaped pointer", operation: listenerAdd(chain, "filters/~01", `{"name":"new"}`)},
		{name: "unknown fields", setup: func(l *listenerv3.Listener) { l.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01}) }, operation: listenerAdd(chain, "filters/0", `{"name":"new"}`)},
		{name: "Any with map values", setup: func(l *listenerv3.Listener) {
			value, err := structpb.NewStruct(map[string]any{"a": "one", "b": "two"})
			require.NoError(t, err)
			config, err := anypb.New(value)
			require.NoError(t, err)
			l.FilterChains[1].Filters[0].ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: config}
		}, operation: listenerAdd(chain, "filters/0", `{"name":"new"}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource := listenerPatchFixture(t)
			if tt.setup != nil {
				tt.setup(resource)
			}
			before := proto.Clone(resource)
			require.False(t, make(listenerPatchState).tryListenerPatch(resource, tt.operation))
			require.True(t, proto.Equal(before, resource), "fallback must leave the resource unchanged")
		})
	}
}

func TestListenerPatchDoesNotModifySharedMessages(t *testing.T) {
	resource := listenerPatchFixture(t)
	shared := resource.FilterChains[0].Filters[0]
	resource.FilterChains[1].Filters[0] = shared
	before := proto.Clone(shared)
	slow := proto.Clone(resource)
	operation := listenerAdd("filter_chains[?@.name == 'one'].filters[?@.name == 'envoy.filters.network.tcp_proxy']", "typed_config/max_early_data_bytes", `8192`)
	require.True(t, make(listenerPatchState).tryListenerPatch(resource, operation))
	require.True(t, proto.Equal(before, shared), "the original shared message must not be changed")
	table := new(types.ResourceVersionTable)
	require.NoError(t, table.AddXdsResource(resourcev3.ListenerType, slow))
	require.NoError(t, processJSONPatchesWithListenerPatches(t.Context(), table, []*ir.EnvoyPatchPolicy{listenerPatchPolicy("listener", operation)}, false))
	require.True(t, proto.Equal(slow, resource))
}

func TestListenerPatchPreservesFailuresAndStatus(t *testing.T) {
	chain := "filter_chains[?@.name == 'one']"
	// A replace uses JSON fallback between supported edits to the same listener.
	replace := listenerAdd(chain+".filters[?@.name == 'envoy.filters.network.tcp_proxy']", "typed_config/stat_prefix", `"updated"`)
	replace.Op = ir.JSONPatchOpReplace
	policies := []*ir.EnvoyPatchPolicy{
		listenerPatchPolicy("listener", listenerAdd(chain, "filters/0", `{"name":"good"}`), replace, listenerAdd(chain, "filters/0", `{"name":""}`), listenerAdd(chain, "filters/0", `{"name":"after-error"}`)),
		listenerPatchPolicy("listener", listenerAdd("filter_chains[?@.name == 'missing']", "filters/0", `{"name":"missing"}`)),
		listenerPatchPolicy("listener", listenerAdd(chain, "filters/0", `{"name":"last"}`)),
	}
	fastTable, slowTable := listenerPatchTable(t, listenerPatchFixture(t)), listenerPatchTable(t, listenerPatchFixture(t))
	fast, slow := make([]*ir.EnvoyPatchPolicy, len(policies)), make([]*ir.EnvoyPatchPolicy, len(policies))
	for i, policy := range policies {
		fast[i], slow[i] = policy.DeepCopy(), policy.DeepCopy()
	}
	fastErr := processJSONPatchesWithListenerPatches(t.Context(), fastTable, fast, true)
	slowErr := processJSONPatchesWithListenerPatches(t.Context(), slowTable, slow, false)
	require.Error(t, slowErr)
	require.EqualError(t, fastErr, slowErr.Error())
	require.True(t, proto.Equal(findXdsListener(fastTable, "listener"), findXdsListener(slowTable, "listener")))
	for _, list := range [][]*ir.EnvoyPatchPolicy{fast, slow} {
		for _, p := range list {
			for i := range p.Status.Ancestors {
				for j := range p.Status.Ancestors[i].Conditions {
					p.Status.Ancestors[i].Conditions[j].LastTransitionTime = metav1.Time{}
				}
			}
		}
	}
	require.Equal(t, slow, fast)
}
