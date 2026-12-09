// Copyright Envoy Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
)

func canonicalPatchListener(listener *listenerv3.Listener) (*listenerv3.Listener, bool) {
	if listener.Validate() != nil {
		return nil, false
	}
	canonical, ok := checkJSONRoundTripCompatibility(listener)
	if !ok || !stableProtoAnyValues(canonical.ProtoReflect(), false) {
		return nil, false
	}
	return canonical, true
}

// checkJSONRoundTripCompatibility verifies that skipping JSON conversion preserves
// listener contents and returns the decoded copy for reuse.
func checkJSONRoundTripCompatibility(listener *listenerv3.Listener) (*listenerv3.Listener, bool) {
	data, err := jsonMarshalOpts.Marshal(listener)
	if err != nil {
		return nil, false
	}
	canonical := new(listenerv3.Listener)
	if err := protojson.Unmarshal(data, canonical); err != nil || !proto.Equal(listener, canonical) {
		return nil, false
	}
	return canonical, true
}

// Any payloads containing maps can be repacked in a different byte order by the
// JSON path. Keep them on that path so skipping it cannot change the result.
func stableProtoAnyValues(message protoreflect.Message, insideAny bool) bool {
	if message.Descriptor().FullName() == "google.protobuf.Any" {
		value, ok := message.Interface().(*anypb.Any)
		if !ok {
			return false
		}
		unpacked, err := anypb.UnmarshalNew(value, proto.UnmarshalOptions{})
		return err == nil && stableProtoAnyValues(unpacked.ProtoReflect(), true)
	}
	stable := true
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		switch {
		case field.IsMap():
			m := value.Map()
			if insideAny && m.Len() > 1 {
				stable = false
				return false
			}
			if field.MapValue().Kind() == protoreflect.MessageKind {
				m.Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
					stable = stableProtoAnyValues(v.Message(), insideAny)
					return stable
				})
			}
		case field.IsList():
			if field.Kind() == protoreflect.MessageKind {
				list := value.List()
				for i := 0; i < list.Len(); i++ {
					if !stableProtoAnyValues(list.Get(i).Message(), insideAny) {
						stable = false
						break
					}
				}
			}
		case field.Kind() == protoreflect.MessageKind:
			stable = stableProtoAnyValues(value.Message(), insideAny)
		}
		return stable
	})
	return stable
}
