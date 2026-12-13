// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"testing"
)

const (
	// copilotFlavorChat is the fine flavor compat.ParseOpenAIChatCompletions
	// stamps; package inference has no constant for it.
	copilotFlavorChat = "openai_chat_completions"

	// Claude Code's interrupt: the aborted tool's result plus the new prompt the
	// person typed, in one user message.
	initMessagesInterrupt = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"[Request interrupted by user for tool use]","is_error":true},{"type":"text","text":"fix X instead"}]}]}`
	// A tool result beside two injected-context blocks only.
	initMessagesToolResultTwoReminders = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a.go"},{"type":"text","text":"<system-reminder>one</system-reminder>"},{"type":"text","text":"  <system-reminder>two</system-reminder>\n"}]}]}`
	// Two consecutive user messages: the tool result, then a typed prompt.
	initMessagesConsecutiveHuman = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a.go"}]},` +
		`{"role":"user","content":[{"type":"text","text":"now delete it"}]}]}`
	// Two consecutive user messages: the tool result, then injected context.
	initMessagesConsecutiveContext = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a.go"}]},` +
		`{"role":"user","content":"<system-reminder>be brief</system-reminder>"}]}`
	// A tool-result turn followed by an assistant prefill.
	initMessagesPrefillAfterTool = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a.go"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"The files are"}]}]}`

	// A tool output, then a prompt the person typed.
	initResponsesToolOutputThenPrompt = `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"list the files"}]},` +
		`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"a.go"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"fix X instead"}]}]}`
	// Codex after an Esc interrupt: the missing output filled with "aborted",
	// the environment context, then the person's new prompt.
	initResponsesCodexInterrupt = `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"list the files"}]},` +
		`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"aborted"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd=/w</environment_context>"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"fix X instead"}]}]}`
	// A context message whose text is a tag block followed by free text.
	initResponsesToolOutputThenMixed = `{"model":"m","input":[` +
		`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"a.go"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"<turn_aborted>x</turn_aborted> please stop"}]}]}`

	// A tool message followed by injected context only.
	initChatToolThenContext = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"ls","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"a.go"},` +
		`{"role":"user","content":"<system-reminder>be brief</system-reminder>"}]}`
	// A tool message followed by a typed prompt.
	initChatToolThenPrompt = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"ls","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"a.go"},` +
		`{"role":"user","content":"fix X instead"}]}`

	// A Messages turn whose last user message is plain text.
	initMessagesUserText = `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
	// A Messages turn whose last user message carries a tool result next to the
	// injected <system-reminder> context Claude Code adds.
	initMessagesToolResult = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a.go"},{"type":"text","text":"<system-reminder>be brief</system-reminder>"}]}]}`
	// A Messages conversation whose tool turn was answered, then the user typed:
	// tools are declared, but the last user turn holds no tool result.
	initMessagesAnsweredThenUser = `{"model":"m","tools":[{"name":"ls","input_schema":{"type":"object"}}],"messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a.go"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"one file"}]},` +
		`{"role":"user","content":[{"type":"text","text":"thanks, now delete it"}]}]}`

	// A Responses input ending with a tool output followed by a user message that
	// carries only injected context.
	initResponsesToolOutputThenContext = `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"list the files"}]},` +
		`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"a.go"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd=/w</environment_context>"}]}]}`
	// A Responses input whose tool turn was answered before a plain user message.
	initResponsesAnsweredThenUser = `{"model":"m","tools":[{"type":"function","name":"shell"}],"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"list the files"}]},` +
		`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"a.go"},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"one file"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"thanks"}]}]}`
	// A Responses input ending with a custom tool's output.
	initResponsesCustomToolOutput = `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"patch it"}]},` +
		`{"type":"custom_tool_call","call_id":"c2","name":"apply_patch","input":"*** Begin Patch"},` +
		`{"type":"custom_tool_call_output","call_id":"c2","output":"done"}]}`
	// A Responses input given as a bare string.
	initResponsesStringInput = `{"model":"m","input":"hi"}`

	// A chat-completions conversation ending with a tool message.
	initChatToolLast = `{"model":"m","messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"ls","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"a.go"}]}`
	// A chat-completions conversation whose last message is the user's.
	initChatUserLast = `{"model":"m","tools":[{"type":"function","function":{"name":"ls"}}],"messages":[` +
		`{"role":"user","content":"list the files"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"ls","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"a.go"},` +
		`{"role":"assistant","content":"one file"},` +
		`{"role":"user","content":"thanks"}]}`
)

type initiatorCase struct {
	name   string
	flavor string
	body   string
	want   string
}

func initiatorCases() []initiatorCase {
	return []initiatorCase{
		{"messages last user turn is text", inference.APIFlavorAnthropicMessages, initMessagesUserText, copilotInitiatorUser},
		{"messages tool_result with system-reminder", inference.APIFlavorAnthropicMessages, initMessagesToolResult, copilotInitiatorAgent},
		{"messages tools declared, answered, user typed", inference.APIFlavorAnthropicMessages, initMessagesAnsweredThenUser, copilotInitiatorUser},
		{"responses tool output then injected context", inference.APIFlavorOpenAIResponses, initResponsesToolOutputThenContext, copilotInitiatorAgent},
		{"responses answered tool turn then user", inference.APIFlavorOpenAIResponses, initResponsesAnsweredThenUser, copilotInitiatorUser},
		{"responses custom tool output", inference.APIFlavorOpenAIResponses, initResponsesCustomToolOutput, copilotInitiatorAgent},
		{"responses string input", inference.APIFlavorOpenAIResponses, initResponsesStringInput, copilotInitiatorUser},
		{"chat ends with a tool message", copilotFlavorChat, initChatToolLast, copilotInitiatorAgent},
		{"chat ends with the user", copilotFlavorChat, initChatUserLast, copilotInitiatorUser},
		{"messages claude code interrupt", inference.APIFlavorAnthropicMessages, initMessagesInterrupt, copilotInitiatorUser},
		{"messages tool_result beside two reminders", inference.APIFlavorAnthropicMessages, initMessagesToolResultTwoReminders, copilotInitiatorAgent},
		{"messages consecutive users, typed prompt last", inference.APIFlavorAnthropicMessages, initMessagesConsecutiveHuman, copilotInitiatorUser},
		{"messages consecutive users, context last", inference.APIFlavorAnthropicMessages, initMessagesConsecutiveContext, copilotInitiatorAgent},
		{"messages assistant prefill after tool_result", inference.APIFlavorAnthropicMessages, initMessagesPrefillAfterTool, copilotInitiatorAgent},
		{"responses tool output then typed prompt", inference.APIFlavorOpenAIResponses, initResponsesToolOutputThenPrompt, copilotInitiatorUser},
		{"responses codex interrupt", inference.APIFlavorOpenAIResponses, initResponsesCodexInterrupt, copilotInitiatorUser},
		{"responses tag block plus free text", inference.APIFlavorOpenAIResponses, initResponsesToolOutputThenMixed, copilotInitiatorUser},
		{"chat tool then injected context", copilotFlavorChat, initChatToolThenContext, copilotInitiatorAgent},
		{"chat tool then typed prompt", copilotFlavorChat, initChatToolThenPrompt, copilotInitiatorUser},
	}
}

func TestCopilotInitiatorFromBody(t *testing.T) {
	for _, tc := range initiatorCases() {
		t.Run(tc.name, func(t *testing.T) {
			if got := copilotInitiatorFromBody(tc.flavor, []byte(tc.body)); got != tc.want {
				t.Fatalf("copilotInitiatorFromBody = %q, want %q", got, tc.want)
			}
		})
	}
	for _, flavor := range []string{inference.APIFlavorAnthropicMessages, inference.APIFlavorOpenAIResponses, copilotFlavorChat, ""} {
		for _, body := range []string{`{not json`, ``, `[]`, `{"messages":"x","input":42}`, `{"messages":[1,"x",null],"input":[1,null]}`} {
			if got := copilotInitiatorFromBody(flavor, []byte(body)); got != copilotInitiatorUser {
				t.Fatalf("copilotInitiatorFromBody(%q, %q) = %q, want user for a malformed body", flavor, body, got)
			}
		}
	}
}

// TestCopilotInitiatorFromRequest runs the same conversations through the
// inbound parsers into the neutral request the translate path dispatches, and
// expects the same answer as the body rule.
func TestCopilotInitiatorFromRequest(t *testing.T) {
	for _, tc := range initiatorCases() {
		t.Run(tc.name, func(t *testing.T) {
			var (
				req inference.Request
				err error
			)
			switch tc.flavor {
			case inference.APIFlavorAnthropicMessages:
				req, err = compat.ParseAnthropicMessages([]byte(tc.body))
			case inference.APIFlavorOpenAIResponses:
				req, err = compat.ParseOpenAIResponses([]byte(tc.body))
			default:
				req, err = compat.ParseOpenAIChatCompletions([]byte(tc.body))
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := copilotInitiatorFromRequest(req); got != tc.want {
				t.Fatalf("copilotInitiatorFromRequest = %q, want %q (messages %+v)", got, tc.want, req.Messages)
			}
		})
	}
	if got := copilotInitiatorFromRequest(inference.Request{}); got != copilotInitiatorUser {
		t.Fatalf("empty request = %q, want user", got)
	}
}

func TestCopilotInjectedContext(t *testing.T) {
	for text, want := range map[string]bool{
		"<system-reminder>be brief</system-reminder>":                     true,
		"  <environment_context>\n<cwd>/w</cwd>\n</environment_context> ": true,
		`<turn_aborted reason="esc">x</turn_aborted>`:                     true,
		"<a>x</a>\n<b>y</b>": true,
		"fix X instead":      false,
		"<system-reminder>x</system-reminder> and more": false,
		"intro <system-reminder>x</system-reminder>":    false,
		"<a>x</b>": false,
		"<a>x":     false,
		"<>x</>":   false,
		"":         false,
		"   ":      false,
	} {
		if got := isInjectedContext(text); got != want {
			t.Errorf("isInjectedContext(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestCopilotInitiatorContext(t *testing.T) {
	if got := copilotInitiatorFromContext(context.Background()); got != copilotInitiatorUser {
		t.Fatalf("no initiator on ctx = %q, want user", got)
	}
	ctx := withCopilotInitiator(context.Background(), copilotInitiatorAgent)
	if got := copilotInitiatorFromContext(ctx); got != copilotInitiatorAgent {
		t.Fatalf("initiator = %q, want agent", got)
	}
	// Anything but the two values reads as user.
	if got := copilotInitiatorFromContext(withCopilotInitiator(context.Background(), "robot")); got != copilotInitiatorUser {
		t.Fatalf("a foreign initiator = %q, want user", got)
	}
}
