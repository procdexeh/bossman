// Bossman Pi extension hook bridge. Installed by `bossman init` to
// <project>/.pi/extensions/bossman.ts. Fail-open: every handler catches errors.
import { spawnSync } from "node:child_process";

const PROJECT_DIR = __BOSSMAN_PROJECT_DIR__;
const BRIEF_MAX_CHARS = 1600;
const SETTLE_BLOCK_LIMIT = 8;

type JsonObject = Record<string, unknown>;

type PiLike = {
  on: (event: string, handler: (event: JsonObject, ctx: CtxLike) => Promise<unknown>) => void;
};

type SessionManagerLike = {
  getSessionId?: () => unknown;
};

type CtxLike = {
  cwd?: unknown;
  sessionManager?: SessionManagerLike;
};

function asString(value: unknown): string {
  return typeof value === "string" ? value : "";
}

function asRecord(value: unknown): JsonObject {
  if (typeof value !== "object" || value === null || Array.isArray(value)) {
    return {};
  }
  return value as JsonObject;
}

function asEntries(value: unknown): unknown[] {
  return Array.isArray(value) ? value : [];
}

function randomSuffix(): string {
  try {
    return Math.random().toString(16).slice(2, 8).padEnd(6, "0");
  } catch {
    return "000000";
  }
}

function skillPath(): string {
  const base = PROJECT_DIR.replace(/\/+$/, "");
  return `${base}/.agents/skills/bossman`;
}

function cwdFrom(ctx: CtxLike): string {
  const cwd = asString(ctx.cwd).trim();
  return cwd || PROJECT_DIR;
}

function sessionIdFrom(ctx: CtxLike): string {
  try {
    const sm = ctx.sessionManager;
    if (!sm || typeof sm.getSessionId !== "function") {
      return "pi-session";
    }
    const id = sm.getSessionId();
    const text = asString(id).trim();
    return text || "pi-session";
  } catch {
    return "pi-session";
  }
}

type RunOptions = {
  cwd: string;
  timeout: number;
  input?: string;
  agentId: string;
};

type RunResult = {
  ok: boolean;
  stdout: string;
};

function runBossman(args: string[], opts: RunOptions): RunResult {
  try {
    const res = spawnSync("bossman", args, {
      cwd: opts.cwd || PROJECT_DIR,
      env: { ...process.env, BOSSMAN_AGENT: opts.agentId },
      encoding: "utf8",
      timeout: opts.timeout,
      ...(opts.input === undefined ? {} : { input: opts.input }),
    });
    if (res.error) {
      return { ok: false, stdout: "" };
    }
    return { ok: res.status === 0, stdout: typeof res.stdout === "string" ? res.stdout : "" };
  } catch {
    return { ok: false, stdout: "" };
  }
}

export default function (pi: PiLike): void {
  const fallbackAgentId = "pi-" + randomSuffix();
  let cachedAgentId = "";
  let briefInjected = false;
  let settleBlocks = 0;

  function resolveAgentId(ctx: CtxLike): string {
    const fromEnv = asString(process.env.BOSSMAN_AGENT).trim();
    if (fromEnv) {
      return fromEnv;
    }
    if (cachedAgentId) {
      return cachedAgentId;
    }
    const sessionId = sessionIdFrom(ctx);
    cachedAgentId = sessionId === "pi-session" ? fallbackAgentId : "pi-" + sessionId.slice(0, 8);
    return cachedAgentId;
  }

  pi.on("resources_discover", async (_event, _ctx) => {
    try {
      return { skillPaths: [skillPath()] };
    } catch {
      return undefined;
    }
  });

  pi.on("session_start", async (_event, _ctx) => {
    try {
      settleBlocks = 0;
    } catch {
      // fail-open
    }
  });

  pi.on("session_compact", async (_event, _ctx) => {
    try {
      briefInjected = false;
    } catch {
      // fail-open
    }
  });

  pi.on("before_agent_start", async (_event, ctx) => {
    try {
      if (briefInjected) {
        return undefined;
      }
      briefInjected = true;
      const agentId = resolveAgentId(ctx);
      const res = runBossman(["prime", "--compact"], {
        cwd: cwdFrom(ctx),
        timeout: 5000,
        agentId,
      });
      if (!res.ok) {
        return undefined;
      }
      const brief = res.stdout.trim();
      if (!brief) {
        return undefined;
      }
      const header =
        `bossman bridge active — use --agent ${agentId} on bossman start/note/done/release ` +
        `(or BOSSMAN_AGENT env) so hook ownership matches.`;
      const content = `${header}\n${brief}`.slice(0, BRIEF_MAX_CHARS);
      return {
        message: {
          customType: "bossman",
          content,
          display: true,
        },
      };
    } catch {
      return undefined;
    }
  });

  // Record touched files on successful tool results via `bossman hook post-tool`.
  pi.on("tool_result", async (event, ctx) => {
    try {
      if (event.isError === true) {
        return undefined;
      }
      const toolName = asString(event.toolName);
      if (toolName !== "bash" && toolName !== "edit" && toolName !== "write") {
        return undefined;
      }
      const input = asRecord(event.input);
      let mappedName = "Write";
      let mappedInput: JsonObject = {};
      if (toolName === "bash") {
        mappedName = "Bash";
        mappedInput = { command: asString(input.command) };
      } else {
        mappedName = toolName === "edit" ? "Edit" : "Write";
        mappedInput = { file_path: asString(input.path) || asString(input.file_path) };
      }
      const agentId = resolveAgentId(ctx);
      const cwd = cwdFrom(ctx);
      const payload = {
        session_id: sessionIdFrom(ctx),
        cwd,
        tool_name: mappedName,
        tool_input: mappedInput,
        agent_id: agentId,
      };
      runBossman(["hook", "post-tool"], {
        cwd,
        timeout: 4000,
        input: JSON.stringify(payload),
        agentId,
      });
      return undefined;
    } catch {
      return undefined;
    }
  });

  // Close-guard continuation via `bossman hook stop`.
  pi.on("agent_before_settle", async (event, ctx) => {
    try {
      if (settleBlocks >= SETTLE_BLOCK_LIMIT) {
        return undefined;
      }
      const agentId = resolveAgentId(ctx);
      const cwd = cwdFrom(ctx);
      const payload = {
        session_id: sessionIdFrom(ctx),
        cwd,
        hook_event_name: "Stop",
        stop_hook_active: settleBlocks > 0,
        agent_id: agentId,
      };
      const res = runBossman(["hook", "stop"], {
        cwd,
        timeout: 5000,
        input: JSON.stringify(payload),
        agentId,
      });
      if (!res.ok) {
        return undefined;
      }
      const parsed = asRecord(JSON.parse(res.stdout));
      const decision = asString(parsed.decision);
      const reason = asString(parsed.reason);
      if (decision !== "block" || !reason.trim()) {
        return undefined;
      }
      settleBlocks += 1;
      return {
        entries: [
          ...asEntries(event.entries),
          {
            type: "custom_message",
            customType: "bossman-close-guard",
            content: reason,
            display: false,
          },
        ],
        continue: true,
      };
    } catch {
      return undefined;
    }
  });
}
