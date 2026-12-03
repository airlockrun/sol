package sol

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/airlockrun/goai"
	"github.com/airlockrun/goai/message"
)

func (r *Runner) prepareMessages(ctx context.Context, canonical []goai.Message) ([]goai.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prepared := canonical
	if r.prepareModelMessages != nil {
		owned, err := cloneModelValue(reflect.ValueOf(canonical), make(map[modelCloneKey]reflect.Value))
		if err != nil {
			return nil, fmt.Errorf("prepare model messages: copy history: %w", err)
		}
		prepared, err = r.prepareModelMessages(ctx, owned.Interface().([]goai.Message))
		if err != nil {
			return nil, fmt.Errorf("prepare model messages: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := validatePreparedMessages(canonical, prepared); err != nil {
			return nil, fmt.Errorf("prepare model messages: %w", err)
		}
	}
	return coalesceConsecutiveUser(redactMessages(prepared, r.agent.Redactor)), nil
}

// Strings, including inline file data, are immutable and shared. Mutable maps,
// slices and pointers retain their concrete types without a JSON round trip.
type modelCloneKey struct {
	typeOf reflect.Type
	ptr    uintptr
	length int
}

func cloneModelValue(v reflect.Value, seen map[modelCloneKey]reflect.Value) (reflect.Value, error) {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v, nil
		}
		value, err := cloneModelValue(v.Elem(), seen)
		if err != nil {
			return reflect.Value{}, err
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(value)
		return out, nil
	case reflect.Map, reflect.Slice, reflect.Pointer:
		if v.IsNil() {
			return v, nil
		}
		key := modelCloneKey{typeOf: v.Type()}
		if v.Kind() == reflect.Map {
			key.ptr = uintptr(v.UnsafePointer())
		} else {
			key.ptr = v.Pointer()
			if v.Kind() == reflect.Slice {
				key.length = v.Len()
			}
		}
		if out, ok := seen[key]; ok {
			return out, nil
		}
		var out reflect.Value
		switch v.Kind() {
		case reflect.Map:
			out = reflect.MakeMapWithSize(v.Type(), v.Len())
		case reflect.Slice:
			out = reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		case reflect.Pointer:
			out = reflect.New(v.Type().Elem())
		}
		seen[key] = out
		if v.Kind() == reflect.Map {
			iter := v.MapRange()
			for iter.Next() {
				k, err := cloneModelValue(iter.Key(), seen)
				if err != nil {
					return reflect.Value{}, err
				}
				value, err := cloneModelValue(iter.Value(), seen)
				if err != nil {
					return reflect.Value{}, err
				}
				out.SetMapIndex(k, value)
			}
		} else if v.Kind() == reflect.Pointer {
			value, err := cloneModelValue(v.Elem(), seen)
			if err != nil {
				return reflect.Value{}, err
			}
			out.Elem().Set(value)
		} else {
			if !modelValueContainsReferences(v.Type().Elem()) {
				reflect.Copy(out, v)
				return out, nil
			}
			for i := 0; i < v.Len(); i++ {
				value, err := cloneModelValue(v.Index(i), seen)
				if err != nil {
					return reflect.Value{}, err
				}
				out.Index(i).Set(value)
			}
		}
		return out, nil
	case reflect.Struct, reflect.Array:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		length := v.Len
		at, target := v.Index, out.Index
		if v.Kind() == reflect.Struct {
			length = v.NumField
			at, target = v.Field, out.Field
		}
		for i := 0; i < length(); i++ {
			if v.Kind() == reflect.Struct && v.Type().Field(i).PkgPath != "" {
				if modelValueContainsReferences(at(i).Type()) {
					return reflect.Value{}, fmt.Errorf("cannot own private mutable field %s.%s", v.Type(), v.Type().Field(i).Name)
				}
				continue
			}
			value, err := cloneModelValue(at(i), seen)
			if err != nil {
				return reflect.Value{}, err
			}
			target(i).Set(value)
		}
		return out, nil
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return reflect.Value{}, fmt.Errorf("cannot own model context value of type %s", v.Type())
	default:
		return v, nil
	}
}

func modelValueContainsReferences(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Map, reflect.Slice, reflect.Pointer, reflect.Interface, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return true
	case reflect.Array:
		return modelValueContainsReferences(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if modelValueContainsReferences(t.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

type modelCallIdentity struct {
	name     string
	provider bool
}

func validatePreparedMessages(canonical, prepared []goai.Message) error {
	if len(prepared) == 0 {
		return errors.New("prepared context is empty")
	}
	// Canonical call IDs can recur in separately completed historical rounds.
	// New context must not add another occurrence of a canonical opaque identity.
	source := make(map[string]map[modelCallIdentity]int)
	for _, msg := range canonical {
		for _, part := range msg.Content.Parts {
			if call, ok := part.(message.ToolCallPart); ok {
				if source[call.ID] == nil {
					source[call.ID] = make(map[modelCallIdentity]int)
				}
				source[call.ID][modelCallIdentity{call.Name, call.ProviderExecuted}]++
			}
		}
	}
	canonicalPending, err := modelPendingCalls(canonical)
	if err != nil {
		return fmt.Errorf("canonical tool identity: %w", err)
	}
	pending, err := modelPendingCalls(prepared)
	if err != nil {
		return err
	}
	for id, identity := range pending {
		if canonicalPending[id] != identity {
			return fmt.Errorf("unpaired prepared tool call %q", id)
		}
	}
	newIDs := make(map[string]bool)
	for _, msg := range prepared {
		for _, part := range msg.Content.Parts {
			call, ok := part.(message.ToolCallPart)
			if !ok {
				continue
			}
			if counts, exists := source[call.ID]; exists {
				identity := modelCallIdentity{call.Name, call.ProviderExecuted}
				if counts[identity] == 0 {
					return fmt.Errorf("prepared tool call collides with canonical identity %q", call.ID)
				}
				counts[identity]--
			} else if newIDs[call.ID] {
				return fmt.Errorf("duplicate prepared tool call %q", call.ID)
			} else {
				newIDs[call.ID] = true
			}
		}
	}
	return nil
}

func modelPendingCalls(messages []goai.Message) (map[string]modelCallIdentity, error) {
	pending := make(map[string]modelCallIdentity)
	for _, msg := range messages {
		seen := make(map[string]bool)
		for _, part := range msg.Content.Parts {
			switch p := part.(type) {
			case message.ToolCallPart:
				if p.ID == "" || p.Name == "" || seen[p.ID] || pending[p.ID].name != "" || msg.Role != message.RoleAssistant {
					return nil, fmt.Errorf("invalid prepared tool call identity %q", p.ID)
				}
				seen[p.ID] = true
				pending[p.ID] = modelCallIdentity{p.Name, p.ProviderExecuted}
			case message.ToolResultPart:
				identity, ok := pending[p.ToolCallID]
				role := message.RoleTool
				if p.ProviderExecuted {
					role = message.RoleAssistant
				}
				if !ok || p.ToolCallID == "" || p.ToolName == "" || identity != (modelCallIdentity{p.ToolName, p.ProviderExecuted}) || msg.Role != role {
					return nil, fmt.Errorf("unmatched prepared tool result %q", p.ToolCallID)
				}
				delete(pending, p.ToolCallID)
			}
		}
	}
	return pending, nil
}
