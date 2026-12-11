import { Buffer } from "node:buffer";
import { createReadStream, createWriteStream } from "node:fs";
import { mkdtemp, rename, rm, stat as statLocal } from "node:fs/promises";
import { basename, dirname, join, resolve } from "node:path";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";

import { BoxforkError, fromResponse, NotFound } from "./errors.js";
import { Connection, type ConnectionOptions, sandboxPath } from "./http.js";

/** A GPU of the host. */
export interface GPU {
  index: number;
  uuid: string;
  name: string;
  memoryMb: number;
  /** The sandbox that has it, or "" if it is free. */
  sandboxId: string;
  /** True when a program outside boxfork is using it. */
  busy: boolean;
  /** True when the driver no longer lists it. It is not handed out. */
  missing: boolean;
  /** True when the last sandbox given it could not use it. It is handed out only when no other GPU will do. */
  suspect: boolean;
}

/** A volume at a path in a sandbox. */
export interface Mount {
  /** The volume's name. */
  name: string;
  /** Where it is in the sandbox: an absolute path. */
  path: string;
  /** True if the sandbox can read the volume but not write to it. */
  readOnly?: boolean;
}

/** Reads a mount written as on the command line: "name:/path", or "name:/path:ro" for read-only. */
export function parseMount(text: string): Mount {
  const parts = text.split(":");
  if ((parts.length !== 2 && parts.length !== 3) || !parts[0] || !parts[1] || (parts.length === 3 && parts[2] !== "ro" && parts[2] !== "rw")) {
    throw new TypeError(`${JSON.stringify(text)} is not a volume to mount: write it as name:/path, or name:/path:ro to mount it read-only`);
  }
  return { name: parts[0], path: parts[1], readOnly: parts[2] === "ro" };
}

/** What the daemon knows about a sandbox. */
export interface SandboxInfo {
  id: string;
  image: string;
  state: string;
  isolation: string;
  cpus: number;
  memoryMb: number;
  gpus: GPU[];
  network: boolean;
  metadata: Record<string, string>;
  createdAt: Date;
  /** When the sandbox is removed. Undefined if it never expires, or while paused. */
  expiresAt?: Date;
  /** The snapshot it was started from, or "". */
  snapshot: string;
  /** True when the sandbox itself was asked which GPUs it sees and named exactly the ones in `gpus`. */
  gpuVerified: boolean;
  /** Seconds it may sit idle before it is suspended; 0, never. */
  suspendAfter: number;
  /**
   * Directories its image keeps in volumes of their own. What is written there is not in a snapshot
   * or a copy of the sandbox, and a sandbox that has any is never suspended.
   */
  unsavedPaths: string[];
  /** The volumes it has mounted: its own and the host's defaults. */
  volumes: Required<Mount>[];
  /**
   * Where a command starts when it names no directory: the working directory of its image. In the
   * process isolation mode it is the sandbox's own folder, the one place besides its writable volumes
   * where a file can be written, and it changes when the sandbox is reset. "" from a daemon that does
   * not say.
   */
  workdir: string;
}

/** How a command ended. */
export interface CommandResult {
  stdout: string;
  stderr: string;
  exitCode: number;
  /** The signal that ended it, such as "SIGKILL", or "". */
  signal: string;
  timedOut: boolean;
  /** True when the output was longer than the daemon keeps and its end was dropped. */
  truncated: boolean;
  /** True when it exited with code 0, with no signal and no timeout. */
  ok: boolean;
}

/** A command run with `check` ended with a non-zero exit code, a signal or a timeout. */
export class CommandError extends BoxforkError {
  constructor(readonly result: CommandResult) {
    const why = result.timedOut
      ? "timed out"
      : result.signal
        ? `was ended by signal ${result.signal}`
        : `exited with code ${result.exitCode}`;
    const tail = (result.stderr || result.stdout).trim().slice(-500);
    super(`the command ${why}` + (tail ? `: ${tail}` : ""));
  }
}

/** A file or directory in a sandbox. */
export interface Entry {
  name: string;
  path: string;
  type: "file" | "dir" | "symlink" | "other";
  size: number;
  /** Permission bits as octal text, such as "0644". */
  mode: string;
  modifiedAt: Date;
}

/* The daemon's JSON. */
interface RawGPU { index: number; uuid: string; name: string; memory_mb: number; sandbox_id?: string; busy?: boolean; missing?: boolean; suspect?: boolean }
interface RawSandbox {
  id: string; image: string; state: string; isolation: string; cpus: number; memory_mb: number;
  gpus?: RawGPU[]; network: boolean; metadata?: Record<string, string>; created_at: string;
  expires_at?: string; snapshot?: string; gpu_verified?: boolean; suspend_after_seconds?: number;
  unsaved_paths?: string[];
  volumes?: { name: string; path: string; read_only?: boolean }[];
  workdir?: string;
}
interface RawVolume { name: string; created_at: string; sandboxes?: string[]; default_path?: string }
interface RawEntry { name: string; path: string; type: Entry["type"]; size: number; mode: string; mtime: string }
interface RawSnapshot { id: string; sandbox_id?: string; image?: string; metadata?: Record<string, string>; created_at: string; excluded_paths?: string[] }
interface RawResult { stdout: string; stderr: string; exit_code: number; signal?: string; timed_out?: boolean; truncated?: boolean; error?: string }
interface RawEvent { type: string; data?: string; exit_code?: number; signal?: string; timed_out?: boolean; error?: string; message?: string; code?: string }

function gpuOf(g: RawGPU, sandboxId = g.sandbox_id ?? ""): GPU {
  return { index: g.index, uuid: g.uuid, name: g.name, memoryMb: g.memory_mb, sandboxId, busy: g.busy ?? false, missing: g.missing ?? false, suspect: g.suspect ?? false };
}

function infoOf(d: RawSandbox): SandboxInfo {
  return {
    id: d.id, image: d.image, state: d.state, isolation: d.isolation, cpus: d.cpus, memoryMb: d.memory_mb,
    gpus: (d.gpus ?? []).map((g) => gpuOf(g, d.id)), network: d.network, metadata: d.metadata ?? {},
    createdAt: new Date(d.created_at), expiresAt: d.expires_at ? new Date(d.expires_at) : undefined,
    snapshot: d.snapshot ?? "", gpuVerified: d.gpu_verified ?? false, suspendAfter: d.suspend_after_seconds ?? 0,
    unsavedPaths: d.unsaved_paths ?? [],
    volumes: (d.volumes ?? []).map((v) => ({ name: v.name, path: v.path, readOnly: v.read_only ?? false })),
    workdir: d.workdir ?? "",
  };
}

function entryOf(e: RawEntry): Entry {
  return { name: e.name, path: e.path, type: e.type, size: e.size, mode: e.mode, modifiedAt: new Date(e.mtime) };
}

function resultOf(r: Omit<CommandResult, "ok">): CommandResult {
  return { ...r, ok: r.exitCode === 0 && !r.signal && !r.timedOut };
}

function decodeBase64(text: string): Uint8Array {
  const raw = atob(text);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

/** The most of one output stream a streamed command's result keeps. */
const KEEP = 4 << 20;

export interface RunOptions {
  /** Directory to run in. It must exist. */
  cwd?: string;
  env?: Record<string, string>;
  /** Kill the command after this many seconds. */
  timeout?: number;
  /** Sent to the command's standard input, which is then closed. Bytes arrive as they are. */
  stdin?: string | Uint8Array;
  /**
   * Called with standard output as it arrives. With this or onStderr the
   * callbacks get all the output, however much, while the result keeps the
   * first 4 MiB of each stream and says so with `truncated`.
   */
  onStdout?: (text: string) => void;
  /** Called with standard error as it arrives. */
  onStderr?: (text: string) => void;
  /** Throw CommandError if the command fails. */
  check?: boolean;
}

/** Runs commands in one sandbox. */
export class Commands {
  constructor(private readonly sandbox: Sandbox) {}

  /**
   * Runs a command and waits for it to end.
   *
   * A string runs under `sh -c`, so pipes and `&&` work; an array runs
   * exactly as given, with nothing re-splitting its arguments. Each call is
   * a new process: a `cd` does not carry over, so use `cwd`.
   */
  async run(cmd: string | string[], options: RunOptions = {}): Promise<CommandResult> {
    const body: Record<string, unknown> = typeof cmd === "string" ? { cmd } : { argv: cmd };
    if (options.cwd) body.cwd = options.cwd;
    if (options.env) body.env = options.env;
    if (options.timeout) body.timeout_seconds = options.timeout;
    if (typeof options.stdin === "string") body.stdin = options.stdin;
    else if (options.stdin !== undefined) body.stdin_base64 = Buffer.from(options.stdin.buffer, options.stdin.byteOffset, options.stdin.byteLength).toString("base64");
    const path = sandboxPath(this.sandbox.id, "/exec");
    let result: CommandResult;
    if (!options.onStdout && !options.onStderr) {
      const d = await this.sandbox.connection.call<RawResult>("POST", path, undefined, body);
      if (d.error) throw new BoxforkError("the command could not be started: " + d.error);
      result = resultOf({
        stdout: d.stdout, stderr: d.stderr, exitCode: d.exit_code, signal: d.signal ?? "",
        timedOut: d.timed_out ?? false, truncated: d.truncated ?? false,
      });
    } else {
      result = await this.stream(path, body, options);
    }
    if (options.check && !result.ok) throw new CommandError(result);
    return result;
  }

  private async stream(path: string, body: Record<string, unknown>, options: RunOptions): Promise<CommandResult> {
    body.stream = true;
    const res = await this.sandbox.connection.open("POST", path, undefined, { json: body });
    // Output is cut into pieces at arbitrary bytes; a character split across
    // two pieces must still come out whole. One decoder per stream does that.
    const decoders = { stdout: new TextDecoder(), stderr: new TextDecoder() };
    // What is kept for the result is bounded, as the daemon bounds it when
    // output is not streamed: a command that never stops printing must not
    // fill this process's memory.
    const kept: Record<"stdout" | "stderr", Uint8Array[]> = { stdout: [], stderr: [] };
    const room = { stdout: KEEP, stderr: KEEP };
    let truncated = false;
    const lines = new TextDecoder();
    let pending = "";
    const reader = res.body!.getReader();
    try {
      for (;;) {
        const { done, value } = await reader.read();
        pending += done ? lines.decode() : lines.decode(value, { stream: true });
        let end: number;
        while ((end = pending.indexOf("\n")) >= 0) {
          const line = pending.slice(0, end).trim();
          pending = pending.slice(end + 1);
          if (!line) continue;
          const ev = JSON.parse(line) as RawEvent;
          if (ev.type === "stdout" || ev.type === "stderr") {
            const data = decodeBase64(ev.data ?? "");
            if (data.length > room[ev.type]) truncated = true;
            if (room[ev.type] > 0) {
              const part = data.subarray(0, room[ev.type]);
              kept[ev.type].push(part);
              room[ev.type] -= part.length;
            }
            const piece = decoders[ev.type].decode(data, { stream: true });
            const callback = ev.type === "stdout" ? options.onStdout : options.onStderr;
            if (callback && piece) callback(piece);
          } else if (ev.type === "exit") {
            if (ev.error) throw new BoxforkError("the command could not be started: " + ev.error);
            return resultOf({
              stdout: new TextDecoder().decode(Buffer.concat(kept.stdout)), stderr: new TextDecoder().decode(Buffer.concat(kept.stderr)),
              exitCode: ev.exit_code ?? -1, signal: ev.signal ?? "", timedOut: ev.timed_out ?? false, truncated,
            });
          } else if (ev.type === "error") {
            // The status said 200 before this happened; the code says what it was.
            if (ev.code) throw fromResponse(200, ev.code, ev.message || "the command failed");
            throw new BoxforkError(ev.message || "the command failed");
          }
        }
        if (done) break;
      }
    } finally {
      reader.cancel().catch(() => {});
    }
    throw new BoxforkError("the connection ended before the command did; whether it finished is not known");
  }
}

export interface WriteOptions {
  /** Make the file executable. */
  executable?: boolean;
  /** Permission bits, such as 0o600. */
  mode?: number;
}

/** Reads and writes files in one sandbox. Paths are absolute. */
export class Files {
  constructor(private readonly sandbox: Sandbox) {}

  private path(rest = ""): string {
    return sandboxPath(this.sandbox.id, "/files" + rest);
  }

  async readBytes(path: string): Promise<Uint8Array> {
    const res = await this.sandbox.connection.open("GET", this.path(), { path });
    const want = res.headers.get("Content-Length");
    let data: Uint8Array;
    try {
      data = new Uint8Array(await res.arrayBuffer());
    } catch {
      throw new BoxforkError(`the download of ${path} was cut short`);
    }
    if (want !== null && data.length !== Number(want)) {
      throw new BoxforkError(`the download of ${path} was cut short: ${data.length} of ${want} bytes arrived`);
    }
    return data;
  }

  /** Reads a text file. */
  async read(path: string): Promise<string> {
    return new TextDecoder("utf-8", { fatal: true }).decode(await this.readBytes(path));
  }

  /** Creates or replaces a file, making directories on the way. Returns its size. */
  async write(path: string, data: string | Uint8Array, options: WriteOptions = {}): Promise<number> {
    const bytes = typeof data === "string" ? new TextEncoder().encode(data) : data;
    const query: Record<string, string> = { path };
    const mode = options.mode ?? (options.executable ? 0o755 : undefined);
    if (mode !== undefined) query.mode = mode.toString(8);
    const res = await this.sandbox.connection.open("PUT", this.path(), query, { bytes, length: bytes.length });
    return ((await res.json()) as { size: number }).size;
  }

  /** Copies a file of this machine into the sandbox, keeping its permissions. */
  async upload(localPath: string, path: string): Promise<number> {
    const st = await statLocal(localPath);
    const query = { path, mode: (st.mode & 0o777).toString(8) };
    const stream = Readable.toWeb(createReadStream(localPath)) as unknown as ReadableStream<Uint8Array>;
    const res = await this.sandbox.connection.open("PUT", this.path(), query, { bytes: stream, length: st.size });
    return ((await res.json()) as { size: number }).size;
  }

  /**
   * Copies a file out of the sandbox, keeping its permissions: the copy gets
   * the file's own permission bits, less this user's umask, as `cp` gives it.
   * Nothing is left under localPath if it fails.
   */
  async download(path: string, localPath: string): Promise<number> {
    const res = await this.sandbox.connection.open("GET", this.path(), { path });
    const want = res.headers.get("Content-Length");
    const mode = parseInt(res.headers.get("X-Boxfork-Mode") ?? "", 8) & 0o777;
    // Written beside the destination and moved into place.
    const folder = await mkdtemp(join(dirname(resolve(localPath)), ".boxfork-download-"));
    const tmp = join(folder, basename(localPath));
    try {
      try {
        // Created with the mode it is to have: the system takes the umask off.
        await pipeline(Readable.fromWeb(res.body as never), createWriteStream(tmp, { mode: mode || 0o666 }));
      } catch (e) {
        throw new BoxforkError(`the download of ${path} was cut short (${(e as Error).message})`);
      }
      const size = (await statLocal(tmp)).size;
      if (want !== null && size !== Number(want)) {
        throw new BoxforkError(`the download of ${path} was cut short: ${size} of ${want} bytes arrived`);
      }
      await rename(tmp, localPath);
      return size;
    } finally {
      await rm(folder, { recursive: true, force: true });
    }
  }

  async list(path: string): Promise<Entry[]> {
    const d = await this.sandbox.connection.call<{ entries: RawEntry[] }>("GET", this.path("/list"), { path });
    return d.entries.map(entryOf);
  }

  async stat(path: string): Promise<Entry> {
    return entryOf(await this.sandbox.connection.call<RawEntry>("GET", this.path("/stat"), { path }));
  }

  async exists(path: string): Promise<boolean> {
    try {
      await this.stat(path);
      return true;
    } catch (e) {
      // Only "no such file" means it does not exist. A missing sandbox, or
      // anything else that was not found, is an error.
      if (e instanceof NotFound && e.code === "not_found") return false;
      throw e;
    }
  }

  /** Removes a file, or a directory and everything in it. */
  async remove(path: string): Promise<void> {
    await this.sandbox.connection.call("DELETE", this.path(), { path });
  }

  async makeDir(path: string): Promise<void> {
    await this.sandbox.connection.call("POST", this.path("/mkdir"), undefined, { path });
  }

  async rename(oldPath: string, newPath: string): Promise<void> {
    await this.sandbox.connection.call("POST", this.path("/rename"), undefined, { from: oldPath, to: newPath });
  }
}

/** The files of a sandbox, saved. New sandboxes can be started from it. */
export class Snapshot {
  readonly id: string;
  /** The sandbox it was taken of. */
  readonly sandboxId: string;
  readonly image: string;
  readonly metadata: Record<string, string>;
  readonly createdAt: Date;
  /**
   * Directories of the sandbox that are not in the snapshot: where it had volumes mounted, and
   * what its image keeps in volumes of its own.
   */
  readonly excludedPaths: string[];

  /** @internal */
  constructor(d: RawSnapshot, private readonly connection: Connection) {
    this.excludedPaths = d.excluded_paths ?? [];
    this.id = d.id;
    this.sandboxId = d.sandbox_id ?? "";
    this.image = d.image ?? "";
    this.metadata = d.metadata ?? {};
    this.createdAt = new Date(d.created_at);
  }

  static async list(options: ConnectionOptions = {}): Promise<Snapshot[]> {
    const conn = new Connection(options);
    const d = await conn.call<{ snapshots: RawSnapshot[] }>("GET", "/v1/snapshots");
    return d.snapshots.map((s) => new Snapshot(s, conn));
  }

  /** Deletes the snapshot. Refused while a sandbox started from it exists. */
  async delete(): Promise<void> {
    await this.connection.call("DELETE", "/v1/snapshots/" + encodeURIComponent(this.id));
  }
}

/**
 * Storage that outlives sandboxes.
 *
 * A sandbox mounts a volume at a path, and what it writes there is still
 * there for the next sandbox that mounts it:
 *
 *     const data = await Volume.create("data");
 *     const a = await Sandbox.create({ volumes: [data.at("/data")] });
 *     await a.run("echo kept > /data/note");
 *     await a.kill();
 *     const b = await Sandbox.create({ volumes: ["data:/data:ro"] });
 *     console.log((await b.run("cat /data/note")).stdout);
 *
 * Sandboxes that mount the same volume share it: it is one directory, not a
 * copy each. That holds for the copies a fork makes too.
 */
export class Volume {
  readonly name: string;
  readonly createdAt: Date;
  /** The ids of the sandboxes that have it mounted. */
  readonly sandboxes: string[];
  /** Where every new sandbox gets it mounted, when the host was set up to share it that way; otherwise "". */
  readonly defaultPath: string;

  /** @internal */
  constructor(d: RawVolume, private readonly connection: Connection) {
    this.name = d.name;
    this.createdAt = new Date(d.created_at);
    this.sandboxes = d.sandboxes ?? [];
    this.defaultPath = d.default_path ?? "";
  }

  /**
   * Makes an empty volume. A name is lower-case letters, digits, '.', '_' and
   * '-'; one that is taken throws an APIError with the code "already_exists".
   */
  static async create(name: string, options: ConnectionOptions = {}): Promise<Volume> {
    const conn = new Connection(options);
    return new Volume(await conn.call<RawVolume>("POST", "/v1/volumes", undefined, { name }), conn);
  }

  /** Lists the volumes on the host. */
  static async list(options: ConnectionOptions = {}): Promise<Volume[]> {
    const conn = new Connection(options);
    const d = await conn.call<{ volumes: RawVolume[] }>("GET", "/v1/volumes");
    return d.volumes.map((v) => new Volume(v, conn));
  }

  /** This volume at a path, to pass to `Sandbox.create({ volumes: [...] })`. */
  at(path: string, options: { readOnly?: boolean } = {}): Mount {
    return { name: this.name, path, readOnly: options.readOnly ?? false };
  }

  /** Deletes the volume and everything in it. Refused while a sandbox has it mounted, a suspended one included. */
  async delete(): Promise<void> {
    await this.connection.call("DELETE", "/v1/volumes/" + encodeURIComponent(this.name));
  }
}

export interface CreateOptions extends ConnectionOptions {
  /** Container image to start from. Left out, the host's default. */
  image?: string;
  /** A snapshot, or its id, to start from instead of an image. */
  snapshot?: string | Snapshot;
  /** Whole GPUs to attach. Throws GPUUnavailable if they are not free. */
  gpu?: number;
  cpus?: number;
  memoryMb?: number;
  /** Lifetime in seconds. Left out, the host's default; 0 never expires. */
  timeout?: number;
  env?: Record<string, string>;
  metadata?: Record<string, string>;
  /** False cuts the sandbox off from the network. */
  network?: boolean;
  /**
   * Seconds the sandbox may sit idle, with no command or file operation and
   * nothing left running in it, before it is suspended: its files are kept,
   * its GPUs are freed for others, and the next command or file operation
   * brings it back, without the processes it had. 0 is never; left out, the
   * host's default.
   */
  suspendAfter?: number;
  /**
   * Volumes to mount, each a Mount (see `Volume.at`) or a string like
   * "data:/data" or "models:/models:ro". A volume must exist: make it with
   * `Volume.create`.
   */
  volumes?: (Mount | string)[];
  /**
   * For a control service in front of many hosts: the labels of the cluster
   * to start the sandbox in, such as `{ region: "eu-west-1" }`. The cluster
   * must have all of them, and the GPUs asked for; with none that matches,
   * APIError with the code "no_cluster". A single host ignores it.
   */
  placement?: Record<string, string>;
}

export interface ForkOptions {
  /** GPUs for each copy. Left out, as many as this sandbox has; 0 for none. */
  gpu?: number;
  /** Lifetime of each copy in seconds. */
  timeout?: number;
  metadata?: Record<string, string>;
}

/**
 * An isolated Linux machine on an boxfork host.
 *
 *     const sbx = await Sandbox.create({ image: "python:3.12", gpu: 1 });
 *     console.log((await sbx.run("nvidia-smi")).stdout);
 *     await sbx.kill();
 */
export class Sandbox {
  readonly id: string;
  readonly commands: Commands;
  readonly files: Files;
  /** The GPUs attached when the sandbox was started. */
  readonly gpus: GPU[];

  /** @internal */
  constructor(info: SandboxInfo, readonly connection: Connection) {
    this.id = info.id;
    this.gpus = info.gpus;
    this.commands = new Commands(this);
    this.files = new Files(this);
  }

  /** Starts a sandbox. */
  static async create(options: CreateOptions = {}): Promise<Sandbox> {
    return Sandbox.createOn(new Connection(options), options);
  }

  /** @internal */
  static async createOn(conn: Connection, options: CreateOptions): Promise<Sandbox> {
    const body: Record<string, unknown> = {};
    if (options.image) body.image = options.image;
    if (options.snapshot) body.snapshot = typeof options.snapshot === "string" ? options.snapshot : options.snapshot.id;
    if (options.gpu) body.gpu = options.gpu;
    if (options.cpus) body.cpus = options.cpus;
    if (options.memoryMb) body.memory_mb = options.memoryMb;
    if (options.timeout !== undefined) body.timeout_seconds = options.timeout;
    if (options.env) body.env = options.env;
    if (options.metadata) body.metadata = options.metadata;
    if (options.network === false) body.network = false;
    if (options.suspendAfter !== undefined) body.suspend_after_seconds = options.suspendAfter;
    if (options.placement && Object.keys(options.placement).length) body.placement = options.placement;
    if (options.volumes?.length) {
      body.volumes = options.volumes.map((v) => {
        const m = typeof v === "string" ? parseMount(v) : v;
        return { name: m.name, path: m.path, read_only: m.readOnly ?? false };
      });
    }
    return new Sandbox(infoOf(await conn.call<RawSandbox>("POST", "/v1/sandboxes", undefined, body)), conn);
  }

  /** Attaches to a sandbox that already exists. */
  static async connect(id: string, options: ConnectionOptions = {}): Promise<Sandbox> {
    const conn = new Connection(options);
    return new Sandbox(infoOf(await conn.call<RawSandbox>("GET", sandboxPath(id))), conn);
  }

  /** Lists the sandboxes on the host. */
  static async list(options: ConnectionOptions = {}): Promise<SandboxInfo[]> {
    const d = await new Connection(options).call<{ sandboxes: RawSandbox[] }>("GET", "/v1/sandboxes");
    return d.sandboxes.map(infoOf);
  }

  /** The sandbox as the daemon sees it now. */
  async info(): Promise<SandboxInfo> {
    return infoOf(await this.connection.call<RawSandbox>("GET", sandboxPath(this.id)));
  }

  /** Runs a command. The same as `commands.run`. */
  run(cmd: string | string[], options: RunOptions = {}): Promise<CommandResult> {
    return this.commands.run(cmd, options);
  }

  /** Saves the sandbox's files as they are now. Running processes are not saved. */
  async snapshot(options: { metadata?: Record<string, string> } = {}): Promise<Snapshot> {
    const d = await this.connection.call<RawSnapshot>("POST", sandboxPath(this.id, "/snapshot"), undefined,
      options.metadata ? { metadata: options.metadata } : {});
    return new Snapshot(d, this.connection);
  }

  /**
   * Makes copies of the sandbox, each a new sandbox with the same files.
   *
   * The copies have none of its running processes, and a change in one does
   * not reach the others. It is all or nothing: if a copy cannot be made,
   * none is.
   */
  async fork(count = 1, options: ForkOptions = {}): Promise<Sandbox[]> {
    const body: Record<string, unknown> = { count };
    if (options.gpu !== undefined) body.gpu = options.gpu;
    if (options.timeout !== undefined) body.timeout_seconds = options.timeout;
    if (options.metadata) body.metadata = options.metadata;
    const d = await this.connection.call<{ sandboxes: RawSandbox[] }>("POST", sandboxPath(this.id, "/fork"), undefined, body);
    return d.sandboxes.map((s) => new Sandbox(infoOf(s), this.connection));
  }

  /**
   * Puts the sandbox back to the files of a snapshot. It keeps its id.
   *
   * Everything written since is lost, and every process stops: a command or
   * file operation that runs at that moment throws {@link SandboxReset}. A
   * download whose data had begun to arrive throws {@link BoxforkError}
   * instead, saying it was cut short: its status was sent before the reset.
   * The id, timeout, metadata, network setting, volumes and GPUs stay. `env` sets
   * environment variables of the new container; left out, those saved in
   * the snapshot apply. A paused sandbox is not reset: resume it first.
   */
  async reset(snapshot: string | Snapshot, options: { env?: Record<string, string> } = {}): Promise<void> {
    const body: Record<string, unknown> = { snapshot: typeof snapshot === "string" ? snapshot : snapshot.id };
    if (options.env) body.env = options.env;
    await this.connection.call("POST", sandboxPath(this.id, "/reset"), undefined, body);
  }

  /** Freezes every process. The timeout stops while it is paused. */
  async pause(): Promise<void> {
    await this.connection.call("POST", sandboxPath(this.id, "/pause"));
  }

  async resume(): Promise<void> {
    await this.connection.call("POST", sandboxPath(this.id, "/resume"));
  }

  /** Makes the sandbox expire this many seconds from now; 0 means never. */
  async setTimeout(seconds: number): Promise<void> {
    await this.connection.call("POST", sandboxPath(this.id, "/timeout"), undefined, { timeout_seconds: seconds });
  }

  /** Removes the sandbox and everything in it. False if it was already gone. */
  async kill(): Promise<boolean> {
    try {
      await this.connection.call("DELETE", sandboxPath(this.id));
      return true;
    } catch (e) {
      if (e instanceof NotFound) return false;
      throw e;
    }
  }

  /** Lets `await using sbx = await Sandbox.create()` remove the sandbox at the end of the block. */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.kill();
  }
}

/** Lists the host's GPUs and which sandbox has each. */
export async function gpus(options: ConnectionOptions = {}): Promise<GPU[]> {
  const d = await new Connection(options).call<{ gpus: RawGPU[] }>("GET", "/v1/gpus");
  return d.gpus.map((g) => gpuOf(g));
}

/** What the daemon runs on. */
export interface HostInfo {
  version: string;
  isolation: string;
  network_isolated: boolean;
  /** Whether the machine's firewall keeps sandboxes from the cloud's metadata service. */
  metadata_blocked: boolean;
  /** Whether snapshot and fork work on this host. */
  snapshots: boolean;
  engine: string;
  engine_version: string;
  gpus: number;
  sandboxes: number;
  /** The name servers a new sandbox gets where the engine names none it can reach. */
  name_servers?: string[];
  /**
   * Where those name servers come from: `--dns`, a resolver file of the machine, the engine, the
   * container the daemon runs in (the process isolation mode), or `none`.
   */
  name_servers_from?: string;
  /** What the kernel holds a sandbox to, as the daemon measured it at its start; only in the process isolation mode. */
  kernel?: KernelInfo;
}

/** What the kernel holds a sandbox of the process isolation mode to, as measured at the daemon's start. */
export interface KernelInfo {
  /** The kernel's release. */
  release: string;
  /** The Landlock ABI of the kernel. */
  landlock_abi: number;
  /** Whether the kernel holds a sandbox to its own range of TCP ports, as measured. */
  ports: boolean;
  /** What stood in the way of that, where something did. */
  ports_why?: string;
  /** The window each sandbox's range of ports comes from, below the ports the kernel picks for itself. */
  ports_from?: number;
  ports_to?: number;
}

export async function hostInfo(options: ConnectionOptions = {}): Promise<HostInfo> {
  return new Connection(options).call<HostInfo>("GET", "/v1/info");
}
