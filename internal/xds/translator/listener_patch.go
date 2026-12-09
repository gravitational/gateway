// Copyright Envoy Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"

	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	"github.com/ohler55/ojg/jp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/envoyproxy/gateway/internal/ir"
	"github.com/envoyproxy/gateway/internal/utils/jsonpatch"
)

// Recognize one named filter chain, optionally followed by one named filter.
// Other JSONPath expressions use the original JSON implementation.
var listenerPatchSelector = regexp.MustCompile(`^filter_chains\[\?\s*@\.name\s*==\s*'([^'\\]+)'\s*\](?:\.filters\[\?\s*@\.name\s*==\s*'([^'\\]+)'\s*\])?$`)

type listenerPatchState map[*listenerv3.Listener]bool

// tryListenerPatch returns true only when the patch was applied and validated.
// A failed or unsupported attempt leaves the listener unchanged for JSON fallback.
func (state listenerPatchState) tryListenerPatch(listener *listenerv3.Listener, operation ir.JSONPatchOperation) bool {
	if listener == nil || operation.Op != ir.JSONPatchOpAdd || operation.JSONPath == nil || operation.Path == nil || operation.Value == nil || *operation.JSONPath == "" || *operation.Path == "" {
		return false
	}
	if safe, checked := state[listener]; checked && !safe {
		return false
	}
	if _, err := jp.ParseString(*operation.JSONPath); err != nil {
		return false
	}
	chain, filter, ok := selectListenerPatchTarget(listener, *operation.JSONPath)
	if !ok {
		return false
	}
	apply, ok := prepareListenerAdd(chain, filter, *operation.Path, operation)
	if !ok {
		return false
	}
	if _, checked := state[listener]; !checked {
		// Stage the first edit on an independent copy so shared filter configurations
		// in other resources are never changed.
		canonical, ok := canonicalPatchListener(listener)
		if !ok {
			state[listener] = false
			return false
		}
		chain, filter, ok = selectListenerPatchTarget(canonical, *operation.JSONPath)
		if !ok {
			return false
		}
		apply, ok = prepareListenerAdd(chain, filter, *operation.Path, operation)
		if !ok {
			return false
		}
		apply()
		if canonical.Validate() != nil {
			return false
		}
		if deepCopyPtr(canonical, listener) != nil {
			return false
		}
		state[listener] = true
		return true
	}
	undo := apply()
	if listener.Validate() != nil {
		undo()
		return false
	}
	return true
}

func selectListenerPatchTarget(listener *listenerv3.Listener, selector string) (*listenerv3.FilterChain, *listenerv3.Filter, bool) {
	match := listenerPatchSelector.FindStringSubmatch(selector)
	if match == nil {
		return nil, nil, false
	}
	var selectedChain *listenerv3.FilterChain
	for _, chain := range listener.FilterChains {
		if chain == nil {
			return nil, nil, false
		}
		if chain.Name == match[1] {
			if selectedChain != nil {
				return nil, nil, false
			}
			selectedChain = chain
		}
	}
	if selectedChain == nil {
		return nil, nil, false
	}
	if match[2] == "" {
		return selectedChain, nil, true
	}
	var selectedFilter *listenerv3.Filter
	for _, filter := range selectedChain.Filters {
		if filter == nil {
			return nil, nil, false
		}
		if filter.Name == match[2] {
			if selectedFilter != nil {
				return nil, nil, false
			}
			selectedFilter = filter
		}
	}
	return selectedChain, selectedFilter, selectedFilter != nil
}

// prepareListenerAdd stages a filter insertion or an edit inside a filter's
// typed_config. Applying the edit returns a function that restores the old value.
func prepareListenerAdd(chain *listenerv3.FilterChain, filter *listenerv3.Filter, path string, operation ir.JSONPatchOperation) (func() func(), bool) {
	path = strings.TrimPrefix(path, "/")
	if filter == nil {
		indexPart, ok := strings.CutPrefix(path, "filters/")
		// An empty filters slice is absent in JSON; adding filters/0 then has different
		// path-creation semantics, which the original implementation handles.
		if !ok || len(chain.Filters) == 0 {
			return nil, false
		}
		index := len(chain.Filters)
		if indexPart != "-" {
			var err error
			index, err = strconv.Atoi(indexPart)
			if err != nil || index < 0 || index > len(chain.Filters) || strconv.Itoa(index) != indexPart {
				return nil, false
			}
		}
		if bytes.Equal(bytes.TrimSpace(operation.Value.Raw), []byte("null")) {
			return nil, false
		}
		addition := new(listenerv3.Filter)
		if err := protojson.Unmarshal(operation.Value.Raw, addition); err != nil || !stableProtoAnyValues(addition.ProtoReflect(), false) {
			return nil, false
		}
		updated := make([]*listenerv3.Filter, len(chain.Filters)+1)
		copy(updated, chain.Filters[:index])
		updated[index] = addition
		copy(updated[index+1:], chain.Filters[index:])
		return func() func() {
			old := chain.Filters
			chain.Filters = updated
			return func() { chain.Filters = old }
		}, true
	}
	suffix, ok := strings.CutPrefix(path, "typed_config/")
	if !ok || suffix == "" || strings.Split(suffix, "/")[0] == "@type" || filter.GetTypedConfig() == nil {
		return nil, false
	}
	document, err := jsonMarshalOpts.Marshal(filter.GetTypedConfig())
	if err != nil {
		return nil, false
	}
	innerPath := "/" + suffix
	inner := operation
	inner.Path, inner.JSONPath = &innerPath, nil
	modified, err := jsonpatch.ApplyJSONPatches(document, inner)
	if err != nil {
		return nil, false
	}
	replacement := new(anypb.Any)
	if err := protojson.Unmarshal(modified, replacement); err != nil || !stableProtoAnyValues(replacement.ProtoReflect(), false) {
		return nil, false
	}
	return func() func() {
		old := filter.ConfigType
		filter.ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: replacement}
		return func() { filter.ConfigType = old }
	}, true
}
