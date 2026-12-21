package opencode

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const flowOptInPrelude = `import { readFile } from "node:fs/promises"
const source = await readFile(process.argv[2], "utf8")
const { default: plugin } = await import("data:text/javascript;base64," + Buffer.from(source).toString("base64"))
const hooks = {}
const updates = []
const session = { metadata: { existing: "keep" } }
let command
let forwarded
const ctx = {
  command: {
    transform: async (callback) => callback({
      add: (definition) => { command = definition },
    }),
  },
  session: {
    hook: async (name, callback) => { hooks[name] = callback },
    get: async () => session,
    update: async (input) => {
      updates.push(input)
      session.metadata = input.metadata
    },
    prompt: async (input) => { forwarded = input },
  },
}
await plugin.setup(ctx)
const contextEvent = (text) => ({
  sessionID: "ses_test",
  messages: [{ role: "user", content: [{ type: "text", text }] }],
})
const calls = async () => (await readFile(process.env.FLOW_TEST_CALLS, "utf8")).trim().split("\n").filter(Boolean)
`

func runFlowOptInScript(t *testing.T, fakeFlow, script string) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is required to execute the installed plugin")
	}
	pluginPath := installTestFlowContextPlugin(t)
	testDir := t.TempDir()
	flowPath := filepath.Join(testDir, "flow")
	if err := os.WriteFile(flowPath, []byte(fakeFlow), 0o755); err != nil {
		t.Fatal(err)
	}
	runnerPath := filepath.Join(testDir, "runner.mjs")
	if err := os.WriteFile(runnerPath, []byte(flowOptInPrelude+script), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", runnerPath, pluginPath)
	cmd.Env = append(os.Environ(),
		"FLOW_BIN="+flowPath,
		"FLOW_TEST_CALLS="+filepath.Join(testDir, "calls"),
		"FLOW_TEST_COUNTER="+filepath.Join(testDir, "counter"),
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("plugin behavior failed: %v\n%s", err, output)
	}
}

func TestFlowContextPluginUnboundSessionStaysOptOut(t *testing.T) {
	fakeFlow := `#!/bin/sh
printf '%s\n' "$*" >> "$FLOW_TEST_CALLS"
if [ "$2" = "session-start" ] && [ "$3" != "--if-bound" ]; then
  printf '%s' '{"hookSpecificOutput":{"additionalContext":"AMBIENT_CONTEXT"}}'
fi
`
	runFlowOptInScript(t, fakeFlow, `
const prompt = { text: "ordinary question" }
await hooks.prompt({ sessionID: "ses_test", prompt })
const event = contextEvent(prompt.text)
await hooks.context(event)
if (event.messages.length !== 1) throw new Error("unbound session received Flow context")
if (prompt.skills) throw new Error("unbound session received the Flow skill")
const invoked = await calls()
if (invoked.join("\n") !== "hook session-start --if-bound") {
  throw new Error("unexpected Flow calls: " + invoked.join(", "))
}
if (updates.length !== 0) throw new Error("unbound session metadata was changed")
`)
}

func TestFlowContextPluginBoundSessionEnablesAndSkipsDuplicatePromptHook(t *testing.T) {
	fakeFlow := `#!/bin/sh
printf '%s\n' "$*" >> "$FLOW_TEST_CALLS"
case "$2" in
  session-start) printf '%s' '{"hookSpecificOutput":{"additionalContext":"SESSION_CONTEXT"}}' ;;
  user-prompt-submit) printf '%s' '{"hookSpecificOutput":{"additionalContext":"TURN_CONTEXT"}}' ;;
esac
`
	runFlowOptInScript(t, fakeFlow, `
const prompt = { text: "bound prompt" }
await hooks.prompt({ sessionID: "ses_test", prompt })
const event = contextEvent(prompt.text)
await hooks.context(event)
await hooks.context(event)
const injected = event.messages[0]?.content?.[0]?.text ?? ""
if (!injected.includes("SESSION_CONTEXT") || !injected.includes("TURN_CONTEXT")) {
  throw new Error("bound session did not receive Flow context")
}
if (!prompt.skills?.some((skill) => skill.id === "flow")) {
  throw new Error("bound first prompt did not attach the Flow skill")
}
if (session.metadata["flow.enabled"] !== true || session.metadata.existing !== "keep") {
  throw new Error("bound session metadata was not merged: " + JSON.stringify(session.metadata))
}
const invoked = await calls()
if (invoked.filter((call) => call === "hook session-start --if-bound").length !== 1) {
  throw new Error("bound check did not run exactly once")
}
if (invoked.filter((call) => call === "hook user-prompt-submit").length !== 1) {
  throw new Error("tool continuation repeated user-prompt-submit")
}
`)
}

func TestFlowContextPluginFlowCommandEnablesSessionAndMergesMetadata(t *testing.T) {
	fakeFlow := `#!/bin/sh
printf '%s\n' "$*" >> "$FLOW_TEST_CALLS"
case "$2" in
  session-start) printf '%s' '{"hookSpecificOutput":{"additionalContext":"SESSION_CONTEXT"}}' ;;
  user-prompt-submit) printf '%s' '{"hookSpecificOutput":{"additionalContext":"TURN_CONTEXT"}}' ;;
esac
`
	runFlowOptInScript(t, fakeFlow, `
if (!command || command.name !== "flow") throw new Error("/flow command was not registered")
await command.execute({
  sessionID: "ses_test",
  prompt: { text: "show my tasks" },
  delivery: "steer",
})
if (!forwarded.skills?.some((skill) => skill.id === "flow")) {
  throw new Error("/flow did not attach the Flow skill")
}
if (session.metadata["flow.enabled"] !== true || session.metadata.existing !== "keep") {
  throw new Error("/flow did not merge session metadata")
}
await hooks.prompt({ sessionID: "ses_test", prompt: forwarded })
const event = contextEvent(forwarded.text)
await hooks.context(event)
const injected = event.messages[0]?.content?.[0]?.text ?? ""
if (!injected.includes("SESSION_CONTEXT") || !injected.includes("TURN_CONTEXT")) {
  throw new Error("/flow did not initialize Flow context")
}
const nextPrompt = { text: "next request" }
await hooks.prompt({ sessionID: "ses_test", prompt: nextPrompt })
if (nextPrompt.skills) throw new Error("Flow skill was attached again on a later prompt")
const invoked = await calls()
if (invoked.some((call) => call === "hook session-start --if-bound")) {
  throw new Error("/flow still performed a binding probe")
}
if (invoked.filter((call) => call === "hook session-start").length !== 1) {
  throw new Error("session-start did not run exactly once")
}
if (invoked.indexOf("hook session-start") > invoked.indexOf("hook user-prompt-submit")) {
  throw new Error("session-start ran after user-prompt-submit")
}
`)
}

func TestFlowContextPluginLateBoundSessionEnablesOnNextPrompt(t *testing.T) {
	fakeFlow := `#!/bin/sh
printf '%s\n' "$*" >> "$FLOW_TEST_CALLS"
if [ "$2" = "session-start" ] && [ "$3" = "--if-bound" ]; then
  count=$(cat "$FLOW_TEST_COUNTER" 2>/dev/null || echo 0)
  count=$((count + 1))
  echo "$count" > "$FLOW_TEST_COUNTER"
  if [ "$count" -eq 1 ]; then exit 0; fi
  printf '%s' '{"hookSpecificOutput":{"additionalContext":"SESSION_CONTEXT"}}'
  exit 0
fi
if [ "$2" = "user-prompt-submit" ]; then
  printf '%s' '{"hookSpecificOutput":{"additionalContext":"TURN_CONTEXT"}}'
fi
`
	runFlowOptInScript(t, fakeFlow, `
const firstPrompt = { text: "ordinary before binding" }
await hooks.prompt({ sessionID: "ses_test", prompt: firstPrompt })
const firstEvent = contextEvent(firstPrompt.text)
await hooks.context(firstEvent)
if (firstEvent.messages.length !== 1) throw new Error("unbound first prompt received Flow context")
const boundPrompt = { text: "bound after flow do --here" }
await hooks.prompt({ sessionID: "ses_test", prompt: boundPrompt })
const boundEvent = contextEvent(boundPrompt.text)
await hooks.context(boundEvent)
const injected = boundEvent.messages[0]?.content?.[0]?.text ?? ""
if (!injected.includes("SESSION_CONTEXT") || !injected.includes("TURN_CONTEXT")) {
  throw new Error("late-bound session did not enable on the next prompt")
}
if (!boundPrompt.skills?.some((skill) => skill.id === "flow")) {
  throw new Error("late-bound prompt did not attach the Flow skill")
}
const invoked = await calls()
if (invoked.filter((call) => call === "hook session-start --if-bound").length !== 2) {
  throw new Error("late binding was not reprobed on the next real prompt")
}
`)
}

func TestFlowContextPluginMetadataEnabledSessionSkipsBindingProbe(t *testing.T) {
	fakeFlow := `#!/bin/sh
printf '%s\n' "$*" >> "$FLOW_TEST_CALLS"
case "$2" in
  session-start) printf '%s' '{"hookSpecificOutput":{"additionalContext":"SESSION_CONTEXT"}}' ;;
  user-prompt-submit) printf '%s' '{"hookSpecificOutput":{"additionalContext":"TURN_CONTEXT"}}' ;;
esac
`
	runFlowOptInScript(t, fakeFlow, `
session.metadata["flow.enabled"] = true
const prompt = { text: "resumed Flow session" }
await hooks.prompt({ sessionID: "ses_test", prompt })
const event = contextEvent(prompt.text)
await hooks.context(event)
if (!prompt.skills?.some((skill) => skill.id === "flow")) {
  throw new Error("metadata-enabled session did not attach the Flow skill")
}
const invoked = await calls()
if (invoked.some((call) => call === "hook session-start --if-bound")) {
  throw new Error("metadata-enabled session repeated the binding probe")
}
if (invoked.indexOf("hook session-start") > invoked.indexOf("hook user-prompt-submit")) {
  throw new Error("metadata-enabled session-start ran after user-prompt-submit")
}
`)
}
