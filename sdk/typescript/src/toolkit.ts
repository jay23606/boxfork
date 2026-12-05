/**
 * Give any model the sandbox tools.
 *
 * The tools are plain JSON Schema, so they fit whichever API a model is
 * served through. A Toolkit hands them over in the shape that API expects
 * and carries out the calls the model makes. Nothing here talks to a model
 * or knows about one.
 */
import { AgentboxError, APIError, NotFound } from "./errors.js";
import { Connection, type ConnectionOptions, sandboxPath } from "./http.js";

/** The shapes tool definitions can be handed over in. */
export type ToolFormat = "openai" | "openai-responses" | "anthropic" | "gemini" | "raw";

type JSONObject = Record<string, unknown>;

/** A tool as the daemon describes it. */
export interface ToolDefinition {
  name: string;
  title: string;
  description: string;
  input_schema: JSONObject;
  read_only: boolean;
  destructive: boolean;
  session_sandbox: boolean;
  /** The longest a call of the tool can take, in seconds, if it can take long. */
  longest_seconds?: number;
}

/** The outcome of a tool call. */
export class ToolResult {
  constructor(
    /** The outcome, written for the model to read. Hand this back to it. */
    readonly text: string,
    /** The same outcome as values, for a program. */
    readonly data: unknown = undefined,
    /** True when the call did not do what was asked. The text says why. */
    readonly isError = false,
    /** The kind of failure, such as "sandbox_not_found"; "" if it worked. */
    readonly code = "",
    /** The id the model gave the call, if it gave one. */
    readonly callId = "",
  ) {}

  /** The result as a `tool` message for a Chat Completions conversation. */
  asOpenAIMessage(): { role: "tool"; tool_call_id: string; content: string } {
    return { role: "tool", tool_call_id: this.callId, content: this.text };
  }

  /** The result as a `tool_result` block for a Messages conversation. */
  asAnthropicBlock(): { type: "tool_result"; tool_use_id: string; content: string; is_error: boolean } {
    return { type: "tool_result", tool_use_id: this.callId, content: this.text, is_error: this.isError };
  }
}

interface RawResult { text?: string; data?: unknown; is_error?: boolean; code?: string; created?: string[]; removed?: string[] }

function strip(schema: unknown, keys: Set<string>): unknown {
  if (Array.isArray(schema)) return schema.map((v) => strip(v, keys));
  if (schema && typeof schema === "object") {
    return Object.fromEntries(Object.entries(schema).filter(([k]) => !keys.has(k)).map(([k, v]) => [k, strip(v, keys)]));
  }
  return schema;
}

const FENCE = /^```[ \t]*([A-Za-z0-9_+-]*)[^\n]*\n([\s\S]*?)^```[ \t]*$/gm;
// How a block of each language is run: file name, command.
const RUNNERS: Record<string, [string, (path: string) => string]> = {
  python: ["snippet.py", (p) => `python3 ${p}`], py: ["snippet.py", (p) => `python3 ${p}`],
  python3: ["snippet.py", (p) => `python3 ${p}`],
  bash: ["snippet.sh", (p) => `bash ${p}`], sh: ["snippet.sh", (p) => `sh ${p}`], shell: ["snippet.sh", (p) => `sh ${p}`],
  javascript: ["snippet.js", (p) => `node ${p}`], js: ["snippet.js", (p) => `node ${p}`],
};

export interface ToolkitOptions extends ConnectionOptions {
  /** Image for the toolkit's own sandbox. Left out, the host's default. */
  image?: string;
  /** GPUs for the toolkit's own sandbox. */
  gpu?: number;
  /** Seconds a sandbox the toolkit started lives without being used. Default 1800. */
  idleTimeout?: number;
  /** Most sandboxes at once; 0 means no cap. Default 16. */
  maxSandboxes?: number;
  /** Leave the toolkit's sandboxes running on close. */
  keep?: boolean;
}

/**
 * One agent's use of the sandbox tools, from start to `close()`.
 *
 * The toolkit gives the model a sandbox of its own the first time a tool
 * needs one, so `sandbox_exec` works with no setup. It keeps the sandboxes
 * the model starts alive while they are used (a command still running in
 * one counts as use), caps how many it may have, and removes them all on
 * `close()` unless `keep` is set. Once closed it carries out no more calls.
 */
export class Toolkit {
  readonly image?: string;
  readonly gpu: number;
  readonly idleTimeout: number;
  readonly maxSandboxes: number;
  readonly keep: boolean;

  private connection: Connection;
  private definitions?: Promise<ToolDefinition[]>;
  private own = "";
  private ownPending?: Promise<{ id: string; isNew: boolean; failure?: ToolResult }>;
  /**
   * Sandboxes this toolkit started and has not removed. The value is whether
   * it looks after their lifetime: true unless the model chose a timeout.
   */
  private readonly started = new Map<string, boolean>();
  /**
   * How many more sandboxes the calls under way may start. They count
   * towards the cap from the moment a call is let through.
   */
  private reserved = 0;
  /** By sandbox, the calls under way that can take long. */
  private readonly long = new Map<string, number>();
  private closed = false;

  constructor(options: ToolkitOptions = {}) {
    this.idleTimeout = options.idleTimeout ?? 1800;
    if (!(this.idleTimeout > 0)) throw new AgentboxError("idleTimeout must be more than zero");
    this.connection = new Connection(options);
    this.image = options.image;
    this.gpu = options.gpu ?? 0;
    this.maxSandboxes = options.maxSandboxes ?? 16;
    this.keep = options.keep ?? false;
  }

  private raw(): Promise<ToolDefinition[]> {
    if (!this.definitions) {
      this.definitions = this.connection.call<{ tools: ToolDefinition[] }>("GET", "/v1/tools").then((d) => d.tools);
      this.definitions.catch(() => { this.definitions = undefined; }); // a failure is not remembered
    }
    return this.definitions;
  }

  /**
   * The tool definitions, in the shape a model API expects.
   *
   * - `"openai"`: Chat Completions function tools. Most providers and local
   *   servers that say they are OpenAI-compatible take this shape.
   * - `"openai-responses"`: the flatter shape of the Responses API.
   * - `"anthropic"`: the Messages API.
   * - `"gemini"`: function declarations, for a tool's `functionDeclarations`.
   * - `"raw"`: as the daemon gives them.
   */
  async tools(format: ToolFormat = "openai"): Promise<JSONObject[]> {
    const defs = await this.raw();
    switch (format) {
      case "raw":
        return defs.map((d) => ({ ...d }));
      case "openai":
        return defs.map((d) => ({ type: "function", function: { name: d.name, description: d.description, parameters: d.input_schema } }));
      case "openai-responses":
        return defs.map((d) => ({ type: "function", name: d.name, description: d.description, parameters: d.input_schema }));
      case "anthropic":
        return defs.map((d) => ({ name: d.name, description: d.description, input_schema: d.input_schema }));
      case "gemini":
        // Its schema dialect is a subset that has no additionalProperties.
        return defs.map((d) => ({ name: d.name, description: d.description, parameters: strip(d.input_schema, new Set(["additionalProperties"])) }));
      default:
        throw new AgentboxError(`unknown format ${JSON.stringify(format)}; use openai, openai-responses, anthropic, gemini or raw`);
    }
  }

  private closedResult(): ToolResult {
    return new ToolResult("This toolkit has been closed and carries out no more calls. Make a new Toolkit.", undefined, true, "closed");
  }

  /**
   * Sets space aside for `want` more sandboxes, or refuses a call that would
   * take the toolkit over its cap. `track` gives the space back.
   */
  private room(want: number): ToolResult | undefined {
    if (this.closed) return this.closedResult();
    const have = this.started.size + this.reserved;
    if (this.maxSandboxes <= 0 || have + want <= this.maxSandboxes) {
      this.reserved += want;
      return undefined;
    }
    const starting = this.reserved ? `, counting ${this.reserved} being started now` : "";
    return new ToolResult(
      `This session may have at most ${this.maxSandboxes} sandboxes at once and has ${have}${starting}. ` +
        "Remove one with sandbox_kill first; sandbox_list shows them.",
      undefined, true, "limit_reached");
  }

  /**
   * Records what a call started and removed, and gives back the space set
   * aside for it.
   *
   * A sandbox started by a call that was still under way when the toolkit
   * was closed is removed here, as close() could not know of it. Those are
   * returned.
   */
  private async track(created: string[] = [], removed: string[] = [], lookedAfter = false, reserved = 0): Promise<string[]> {
    this.reserved -= reserved;
    const late = this.closed && !this.keep ? [...created] : [];
    if (!late.length) for (const id of created) this.started.set(id, lookedAfter);
    for (const id of removed) {
      this.started.delete(id);
      if (this.own === id) this.own = "";
    }
    await Promise.all(late.map(async (id) => {
      try {
        await this.connection.call("DELETE", sandboxPath(id));
      } catch (e) {
        if (e instanceof NotFound) return;
        if (!(e instanceof AgentboxError)) throw e;
        this.started.set(id, lookedAfter); // listed, so that close() can be called again
      }
    }));
    return late;
  }

  private call(name: string, args: JSONObject): Promise<RawResult> {
    return this.connection.call<RawResult>("POST", "/v1/tools/" + encodeURIComponent(name), undefined, args);
  }

  /** The longest a call of the named tool can take, in seconds; of any tool with no name. */
  private async longest(name?: string): Promise<number> {
    return Math.max(0, ...(await this.raw()).filter((d) => name === undefined || d.name === name).map((d) => d.longest_seconds ?? 0));
  }

  /**
   * Makes a call, keeping the sandbox it runs in for as long as the call can
   * take. A sandbox's expiry is otherwise only pushed back when a call
   * returns, so a command longer than what was left would lose its sandbox
   * half-way.
   */
  private async held(name: string, args: JSONObject): Promise<RawResult> {
    const id = args.sandbox_id;
    if (typeof id !== "string" || !id || (await this.longest(name)) <= 0) return this.call(name, args);
    this.long.set(id, (this.long.get(id) ?? 0) + 1);
    try {
      await this.touch(id);
      return await this.call(name, args);
    } finally {
      const left = (this.long.get(id) ?? 0) - 1;
      if (left > 0) this.long.set(id, left);
      else this.long.delete(id);
    }
  }

  private ownSandbox(): Promise<{ id: string; isNew: boolean; failure?: ToolResult }> {
    if (this.own) return Promise.resolve({ id: this.own, isNew: false });
    // Calls that arrive while the sandbox is being started wait for that one.
    if (this.ownPending) return this.ownPending.then((r) => ({ ...r, isNew: false }));
    this.ownPending = (async () => {
      const full = this.room(1);
      if (full) return { id: "", isNew: false, failure: full };
      let reserved = 1;
      try {
        const args: JSONObject = { timeout_seconds: this.idleTimeout };
        if (this.image) args.image = this.image;
        if (this.gpu) args.gpu = this.gpu;
        const res = await this.call("sandbox_create", args);
        const id = !res.is_error && res.created?.length === 1 ? res.created[0]! : "";
        const late = await this.track(res.created, [], true, reserved);
        reserved = 0;
        if (late.length) return { id: "", isNew: false, failure: this.closedResult() };
        if (!id) {
          return {
            id: "", isNew: false,
            failure: new ToolResult("A sandbox for this session could not be started. " + (res.text ?? ""), undefined, true, res.code || "failed"),
          };
        }
        this.own = id;
        return { id, isNew: true };
      } finally {
        if (reserved) await this.track([], [], false, reserved);
      }
    })().finally(() => { this.ownPending = undefined; });
    return this.ownPending;
  }

  /**
   * Carries out one tool call and returns what to hand back to the model.
   *
   * `args` is the call's arguments as an object, or as the JSON text models
   * produce. A call that fails does not throw: the result says what went
   * wrong in words the model can act on, with `isError` set.
   */
  async runTool(name: string, args: unknown = {}, callId = ""): Promise<ToolResult> {
    const failed = (text: string, code: string) => new ToolResult(text, undefined, true, code, callId);
    try {
      const names = (await this.raw()).map((d) => d.name);
      if (typeof name !== "string" || !names.includes(name)) {
        // Said here: a name is part of an address, and one that is not a
        // tool's is not sent anywhere.
        return failed(`There is no tool named ${JSON.stringify(name) ?? String(name)}. The tools are: ${names.join(", ")}.`, "unknown_tool");
      }
      return await this.run(name, args, callId, failed);
    } catch (e) {
      if (e instanceof APIError) return failed(`The agentbox daemon refused the call: ${e.message}`, e.code);
      if (e instanceof AgentboxError) return failed(e.message, "unreachable");
      throw e;
    }
  }

  private async run(name: string, given: unknown, callId: string, failed: (text: string, code: string) => ToolResult): Promise<ToolResult> {
    if (given === undefined || given === null || given === "") given = {};
    if (typeof given === "string") {
      try {
        given = JSON.parse(given);
      } catch (e) {
        return failed(`Invalid arguments: they are not valid JSON (${(e as Error).message}).`, "invalid_request");
      }
    }
    if (!given || typeof given !== "object" || Array.isArray(given)) {
      return failed("Invalid arguments: they must be a JSON object.", "invalid_request");
    }
    const args: JSONObject = { ...(given as JSONObject) };
    const withId = (r: ToolResult) => new ToolResult(r.text, r.data, r.isError, r.code, callId);
    if (this.closed) return withId(this.closedResult());

    let note = "";
    const sessionTools = new Set((await this.raw()).filter((d) => d.session_sandbox).map((d) => d.name));
    // Left out, null or empty, the toolkit's own sandbox is meant. A
    // sandbox_id of any other kind is the daemon's to refuse.
    const own = sessionTools.has(name) && (args.sandbox_id === undefined || args.sandbox_id === null || args.sandbox_id === "");
    if (own) {
      const { id, isNew, failure } = await this.ownSandbox();
      if (failure) return withId(failure);
      args.sandbox_id = id;
      if (isNew) note = `Sandbox ${id} was started for this session and is used whenever sandbox_id is left out.`;
    }

    // A sandbox the model starts without choosing a timeout is looked after
    // by the toolkit: it lives while it is used.
    let lookedAfter = false;
    let reserved = 0;
    if (name === "sandbox_create" || name === "sandbox_fork") {
      const count = args.count;
      // Counted as the daemon reads it: any other spelling of count, or a
      // count that is not a whole number, is refused there.
      const want = name === "sandbox_fork" && typeof count === "number" && Number.isInteger(count) && count > 1 ? count : 1;
      const full = this.room(want);
      if (full) return withId(full);
      reserved = want;
      if (!("timeout_seconds" in args)) {
        args.timeout_seconds = this.idleTimeout;
        lookedAfter = true;
      }
    }

    let res: RawResult;
    let late: string[];
    try {
      res = await this.held(name, args);
      if (own && res.code === "sandbox_not_found") {
        // The toolkit's sandbox expired or was removed behind its back. The
        // call did nothing, so it is safe to make again in a new one.
        const gone = args.sandbox_id as string;
        await this.track([], [gone]);
        const { id, failure } = await this.ownSandbox();
        if (failure) return withId(failure);
        args.sandbox_id = id;
        res = await this.held(name, args);
        note = `The session's sandbox ${gone} no longer existed (it expired or was removed), so a new, empty one, ${id}, was started. Files from before are gone.`;
      }
      late = await this.track(res.created, res.removed, lookedAfter, reserved);
      reserved = 0;
    } finally {
      if (reserved) await this.track([], [], false, reserved);
    }
    if (late.length) {
      return failed(`The toolkit was closed while this call was under way, so what the call started was removed again: ${late.join(", ")}.`, "closed");
    }
    await this.touch(args.sandbox_id);
    const text = note ? note + "\n\n" + (res.text ?? "") : (res.text ?? "");
    return new ToolResult(text, res.data, Boolean(res.is_error), res.code ?? "", callId);
  }

  /**
   * Pushes back the expiry of a sandbox the toolkit looks after: to the idle
   * time from now, and by as much more as a call can take for as long as one
   * that can take long is under way in it.
   */
  private async touch(id: unknown): Promise<void> {
    if (typeof id !== "string" || !this.started.get(id)) return;
    const more = (await this.longest().catch(() => 0));
    const seconds = this.idleTimeout + ((this.long.get(id) ?? 0) > 0 ? more : 0);
    try {
      await this.connection.call("POST", sandboxPath(id, "/timeout"), undefined, { timeout_seconds: seconds });
    } catch (e) {
      if (!(e instanceof AgentboxError)) throw e; // one that is gone is found out on its next use
    }
  }

  /**
   * Carries out a tool call as a model API returned it.
   *
   * Takes the tool-call objects of the common APIs: Chat Completions
   * (`call.function.name` and `.arguments`), Responses (`name`, `arguments`,
   * `call_id`), Messages (`name`, `input`, `id`) and Gemini (`name`, `args`).
   * The result carries the call's id, for the message that hands it back.
   */
  async runToolCall(call: unknown): Promise<ToolResult> {
    const c = (call ?? {}) as Record<string, unknown>;
    const callId = String(c.call_id ?? c.id ?? "");
    const fn = c.function as Record<string, unknown> | undefined;
    const name = fn ? fn.name : c.name;
    const args = fn ? fn.arguments : (c.input ?? c.arguments ?? c.args);
    if (typeof name !== "string" || !name) {
      return new ToolResult("The tool call names no tool.", undefined, true, "invalid_request", callId);
    }
    return this.runTool(name, args, callId);
  }

  /**
   * For a model without tool calling: runs the code in its reply.
   *
   * Finds the fenced code blocks marked python, bash, sh or javascript in
   * `text`, runs each in turn in the toolkit's own sandbox, and returns their
   * output as text to send back to the model. Returns undefined if the reply
   * holds no such block. Blocks in other languages, or with no language, are
   * left alone: they are usually output or examples.
   */
  async runCodeBlocks(text: string, options: { timeout?: number; workdir?: string } = {}): Promise<string | undefined> {
    const workdir = (options.workdir ?? "/tmp").replace(/\/+$/, "");
    const outputs: string[] = [];
    let n = 0;
    for (const match of text.matchAll(FENCE)) {
      n++;
      const lang = match[1] ?? "";
      const code = match[2] ?? "";
      const runner = RUNNERS[lang.toLowerCase()];
      if (!runner || !code.trim()) continue;
      const path = `${workdir}/agentbox-block-${n}-${runner[0]}`;
      const written = await this.runTool("sandbox_write_file", { path, content: code });
      if (written.isError) {
        outputs.push(`[block ${n}, ${lang}] could not be run: ${written.text}`);
        continue;
      }
      const ran = await this.runTool("sandbox_exec", { command: runner[1](path), timeout_seconds: options.timeout ?? 120 });
      outputs.push(`[block ${n}, ${lang}]\n${ran.text}`);
    }
    return outputs.length ? outputs.join("\n\n") : undefined;
  }

  /** The sandboxes this toolkit started and has not removed. */
  get sandboxes(): string[] {
    return [...this.started.keys()];
  }

  /**
   * Removes the sandboxes the toolkit started, unless it was told to keep them.
   *
   * From here on the toolkit carries out no more calls, and what a call still
   * under way starts is removed as soon as that call returns.
   *
   * Every sandbox is tried. If some could not be removed, throws
   * AgentboxError naming them; they stay in `sandboxes`, so `close()` can be
   * called again, and otherwise they expire on their own.
   */
  async close(): Promise<void> {
    this.closed = true;
    if (this.keep) return;
    const left: string[] = [];
    await Promise.all(this.sandboxes.map(async (id) => {
      try {
        await this.connection.call("DELETE", sandboxPath(id));
      } catch (e) {
        // Already gone is what was wanted.
        if (!(e instanceof NotFound)) {
          if (!(e instanceof AgentboxError)) throw e;
          left.push(`${id} (${e.message})`);
          return;
        }
      }
      await this.track([], [id]);
    }));
    if (left.length) {
      throw new AgentboxError("these sandboxes could not be removed and are left to expire: " + left.sort().join("; "));
    }
  }

  /** Lets `await using kit = new Toolkit()` close the toolkit at the end of the block. */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }
}
