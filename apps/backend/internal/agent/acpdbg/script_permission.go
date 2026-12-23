package acpdbg

import (
	"encoding/json"
	"fmt"
	"reflect"
)

const (
	methodRequestPermission = "session/request_permission"
	permissionAllowOnce     = "allow_once"
	permissionRejectOnce    = "reject_once"
)

// answerRequest replies to an agent-initiated request. Permission requests
// are matched against the script's exact inputs; everything else keeps the
// debugger's method-not-found reply.
func (s *scriptRun) answerRequest(frame Frame) error {
	if frame.Method() != methodRequestPermission {
		return s.send(NewMethodNotFound(frame.ID(), frame.Method()))
	}
	params, _ := frame[keyParams].(map[string]any)
	toolCall, _ := params["toolCall"].(map[string]any)
	options, _ := params["options"].([]any)
	if s.permissionAllowed(toolCall) {
		if optionID := permissionOption(options, permissionAllowOnce); optionID != "" {
			return s.send(permissionReply(frame.ID(), optionID))
		}
		_ = s.send(rejectPermission(frame.ID(), options))
		return fmt.Errorf("permission request offered no one-shot approval for %s", describeToolCall(toolCall))
	}
	_ = s.send(rejectPermission(frame.ID(), options))
	return fmt.Errorf("out-of-scope permission request for %s", describeToolCall(toolCall))
}

// permissionAllowed compares the request's structured input with each unused
// rule and uses up the one that matches. Values are compared after a JSON
// round trip so numbers and nesting compare the same way the wire carries them.
func (s *scriptRun) permissionAllowed(toolCall map[string]any) bool {
	input, ok := toolCall[keyRawInput].(map[string]any)
	if !ok {
		return false
	}
	kind, _ := toolCall[keyKind].(string)
	for i, rule := range s.script.Permissions {
		if s.usedPermissions[i] || (rule.Kind != "" && rule.Kind != kind) {
			continue
		}
		if reflect.DeepEqual(normalizeJSON(rule.Input), normalizeJSON(input)) {
			s.usedPermissions[i] = true
			return true
		}
	}
	return false
}

func normalizeJSON(value any) any {
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return out
}

func permissionOption(options []any, kind string) string {
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		if option[keyKind] == kind {
			id, _ := option[keyOptionID].(string)
			return id
		}
	}
	return ""
}

func permissionReply(id any, optionID string) Frame {
	return Frame{keyJSONRPC: jsonRPCVersion, "id": id, keyResult: map[string]any{
		keyOutcome: map[string]any{keyOutcome: "selected", keyOptionID: optionID},
	}}
}

// rejectPermission selects the offered one-shot rejection, or cancels the
// request when none is offered. It never selects an approval.
func rejectPermission(id any, options []any) Frame {
	if optionID := permissionOption(options, permissionRejectOnce); optionID != "" {
		return permissionReply(id, optionID)
	}
	return Frame{keyJSONRPC: jsonRPCVersion, "id": id, keyResult: map[string]any{
		keyOutcome: map[string]any{keyOutcome: outcomeCancelled},
	}}
}

func describeToolCall(toolCall map[string]any) string {
	data, err := json.Marshal(map[string]any{keyKind: toolCall[keyKind], keyRawInput: toolCall[keyRawInput]})
	if err != nil {
		return "an unreadable tool call"
	}
	return string(data)
}
