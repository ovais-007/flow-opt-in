import { spawn } from "node:child_process"

const FLOW = process.env.FLOW_BIN ?? "flow"

const run = (command, args, input) =>
  new Promise((resolve) => {
    const child = spawn(command, args, { stdio: ["pipe", "pipe", "ignore"] })
    let stdout = ""
    const timer = setTimeout(() => {
      child.kill("SIGKILL")
      child.stdout.destroy()
      resolve({ ok: false, text: "" })
    }, 15000)
    child.stdout.on("data", (chunk) => {
      stdout += chunk.toString()
    })
    child.on("error", () => {
      clearTimeout(timer)
      resolve({ ok: false, text: "" })
    })
    child.on("close", (code) => {
      clearTimeout(timer)
      resolve({ ok: code === 0, text: stdout })
    })
    child.stdin.on("error", () => {})
    if (input !== undefined) child.stdin.write(input)
    child.stdin.end()
  })

const runFlowHook = async (subcommand, stdinJson, flags = []) => {
  const result = await run(FLOW, ["hook", subcommand, ...flags], stdinJson)
  if (!result.ok) return { ok: false, context: "" }
  const text = result.text.trim()
  if (!text) return { ok: true, context: "" }
  try {
    const parsed = JSON.parse(text)
    return { ok: true, context: parsed.hookSpecificOutput?.additionalContext ?? "" }
  } catch {
    return { ok: false, context: "" }
  }
}

export default {
  id: "flow-context",
  async setup(ctx) {
    const pendingSessionContext = new Map()
    const pendingTurnContext = new Map()
    const sessionStartSeen = new Set()
    const sessionStartPending = new Set()
    const enabledSessions = new Set()
    const bindingChecked = new Set()
    const bindingChecks = new Map()
    const flowSkillAttached = new Set()

    const enableSession = async (sessionID) => {
      const session = await ctx.session.get({ sessionID })
      await ctx.session.update({
        sessionID,
        metadata: { ...session.metadata, "flow.enabled": true },
      })
      enabledSessions.add(sessionID)
    }

    const attachFlowSkill = (sessionID, prompt) => {
      if (flowSkillAttached.has(sessionID)) return
      const skills = prompt.skills ?? (prompt.skills = [])
      if (!skills.some((skill) => skill.id === "flow")) skills.push({ id: "flow" })
      flowSkillAttached.add(sessionID)
    }

    const ensureEnabled = async (sessionID, reprobe = false) => {
      if (enabledSessions.has(sessionID)) return true
      if (bindingChecked.has(sessionID) && !reprobe) return false
      if (!bindingChecks.has(sessionID)) {
        const check = (async () => {
          const session = await ctx.session.get({ sessionID })
          if (session.metadata?.["flow.enabled"] === true) {
            enabledSessions.add(sessionID)
            return true
          }
          const result = await runFlowHook(
            "session-start",
            JSON.stringify({ session_id: sessionID }),
            ["--if-bound"],
          )
          if (!result.ok) return false
          if (!result.context) {
            bindingChecked.add(sessionID)
            return false
          }
          await enableSession(sessionID)
          bindingChecked.add(sessionID)
          sessionStartSeen.add(sessionID)
          pendingSessionContext.set(sessionID, result.context)
          return true
        })().finally(() => {
          bindingChecks.delete(sessionID)
        })
        bindingChecks.set(sessionID, check)
      }
      return bindingChecks.get(sessionID)
    }

    const ensureSessionStart = async (sessionID) => {
      if (sessionStartSeen.has(sessionID) || sessionStartPending.has(sessionID)) return
      sessionStartPending.add(sessionID)
      try {
        const result = await runFlowHook("session-start", JSON.stringify({ session_id: sessionID }))
        if (result.ok) {
          sessionStartSeen.add(sessionID)
          if (result.context) pendingSessionContext.set(sessionID, result.context)
        }
      } finally {
        sessionStartPending.delete(sessionID)
      }
    }

    await ctx.command.transform((editor) => {
      editor.add({
        name: "flow",
        description: "Enable Flow for this session",
        execute: async ({ sessionID, prompt, delivery }) => {
          await enableSession(sessionID)
          attachFlowSkill(sessionID, prompt)
          await ctx.session.prompt({
            ...prompt,
            sessionID,
            text: prompt.text.trim() || "Initialize Flow for this session.",
            delivery,
          })
        },
      })
    })

    await ctx.session.hook("prompt", async (event) => {
      try {
        const sessionID = event.sessionID
        if (!(await ensureEnabled(sessionID, true))) return
        await ensureSessionStart(sessionID)
        attachFlowSkill(sessionID, event.prompt)
        pendingTurnContext.delete(sessionID)
        const turnResult = await runFlowHook(
          "user-prompt-submit",
          JSON.stringify({ session_id: sessionID, prompt: event.prompt.text }),
        )
        if (turnResult.ok && turnResult.context) pendingTurnContext.set(sessionID, turnResult.context)
      } catch {}
    })

    await ctx.session.hook("context", async (event) => {
      try {
        const sessionID = event.sessionID
        if (!(await ensureEnabled(sessionID))) return
        await ensureSessionStart(sessionID)
        const injections = []
        const sessionContext = pendingSessionContext.get(sessionID)
        if (sessionContext) {
          pendingSessionContext.delete(sessionID)
          injections.push(sessionContext)
        }
        const turnInjection = pendingTurnContext.get(sessionID)
        if (turnInjection) {
          pendingTurnContext.delete(sessionID)
          injections.push(turnInjection)
        }
        if (injections.length === 0 || !Array.isArray(event.messages)) return
        const text = `<flow-context>\n${injections.join("\n\n")}\n</flow-context>`
        const alreadyPresent = event.messages.some((message) =>
          message.content?.some((part) => part.type === "text" && part.text?.includes("<flow-context>")),
        )
        if (!alreadyPresent) {
          event.messages.unshift({ role: "user", content: [{ type: "text", text }] })
        }
      } catch {}
    })
  },
}
