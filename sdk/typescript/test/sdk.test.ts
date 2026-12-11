// Tests of the SDK against the daemon's real API on an in-memory engine.
//
// Run from the repository root with `make test-typescript`, which builds the
// test server first. Its sandboxes are ordinary processes of this machine,
// so every path used here is under the server's own temporary directory.
import { afterAll, afterEach, beforeAll, describe, expect, test } from "bun:test";
import { type ChildProcessWithoutNullStreams, spawn } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { type AddressInfo, createServer } from "node:net";
import { basename, join } from "node:path";
import { createInterface } from "node:readline";

import {
  BoxforkError, APIError, CommandError, DaemonUnreachable, GPUUnavailable, gpus, hostInfo, NotFound, parseMount,
  Sandbox, SandboxReset, Snapshot, Toolkit, Unauthorized, Volume,
} from "../src/index.ts";

let server: ChildProcessWithoutNullStreams;
let DIR = "";
const p = (...parts: string[]) => join(DIR, ...parts);
const now = () => Date.now() / 1000;
const near = (a: number, b: number, delta = 10) => expect(Math.abs(a - b)).toBeLessThan(delta);

beforeAll(async () => {
  const binary = process.env.BOXFORK_TESTSERVER || join(import.meta.dir, "..", "..", "..", "bin", "boxfork-testserver");
  server = spawn(binary, ["--gpus", "1"]);
  const first = await new Promise<string>((ok) => createInterface(server.stdout).once("line", ok));
  const hello = JSON.parse(first) as { url: string; key: string; dir: string };
  process.env.BOXFORK_URL = hello.url;
  process.env.BOXFORK_API_KEY = hello.key;
  DIR = hello.dir;
});

afterAll(() => {
  server.stdin.end();
});

afterEach(async () => {
  for (const info of await Sandbox.list()) await (await Sandbox.connect(info.id)).kill();
  for (const snap of await Snapshot.list()) await snap.delete();
  for (const volume of await Volume.list()) await volume.delete();
});

async function rejects<T extends Error>(promise: Promise<unknown>, kind: new (...args: never[]) => T): Promise<T> {
  try {
    await promise;
  } catch (e) {
    expect(e).toBeInstanceOf(kind);
    return e as T;
  }
  throw new Error(`nothing was thrown; expected ${kind.name}`);
}

describe("commands", () => {
  test("create and describe", async () => {
    const before = now();
    const sbx = await Sandbox.create({ image: "python:3.12", timeout: 600, cpus: 2, memoryMb: 512, metadata: { job: "7" }, network: false });
    const info = await sbx.info();
    expect(sbx.id.startsWith("sbx_")).toBe(true);
    expect([info.image, info.state, info.cpus, info.memoryMb, info.network, info.metadata]).toEqual(["python:3.12", "running", 2, 512, false, { job: "7" }]);
    near(info.expiresAt!.getTime() / 1000, before + 600);
    near(info.createdAt.getTime() / 1000, before);
    expect((await Sandbox.list()).map((s) => s.id)).toEqual([sbx.id]);
    expect((await (await Sandbox.connect(sbx.id)).info()).metadata).toEqual({ job: "7" });
    // 0 means it never expires; left out, the host's default applies.
    expect((await (await Sandbox.create({ timeout: 0 })).info()).expiresAt).toBeUndefined();
    expect((await (await Sandbox.create()).info()).expiresAt).toBeInstanceOf(Date);
    // Suspended when idle only if asked, and never sooner than the host allows.
    expect(info.suspendAfter).toBe(0);
    expect((await (await Sandbox.create({ suspendAfter: 90 })).info()).suspendAfter).toBe(90);
    expect((await (await Sandbox.create({ suspendAfter: 0 })).info()).suspendAfter).toBe(0);
    const bad = await rejects(Sandbox.create({ suspendAfter: 2 }), APIError);
    expect([bad.code, (await Sandbox.list()).length]).toEqual(["invalid_request", 5]);
    // A placement is for a control service; one host takes it and ignores it.
    const placed = await Sandbox.create({ placement: { region: "eu-west-1", cloud: "aws" } });
    expect((await placed.run("echo placed")).stdout).toBe("placed\n");
  });

  test("run", async () => {
    const sbx = await Sandbox.create();
    let r = await sbx.run("echo out; echo err >&2; exit 3");
    expect([r.stdout, r.stderr, r.exitCode, r.ok]).toEqual(["out\n", "err\n", 3, false]);
    expect((await sbx.commands.run("true")).ok).toBe(true);
    // An array is run exactly as given: nothing re-splits or expands it.
    r = await sbx.run(["printf", "%s|", "a b", "$HOME", "c;d"]);
    expect(r.stdout).toBe("a b|$HOME|c;d|");
    r = await sbx.run('cat; echo " $WHO $(basename "$PWD")"', { stdin: "piped in", env: { WHO: "me" }, cwd: DIR });
    expect(r.stdout).toBe(`piped in me ${basename(DIR)}\n`);
    expect((await sbx.run("printf 'h\\xc3\\xa9llo'")).stdout).toBe("héllo");
  });

  test("timeout and check", async () => {
    const sbx = await Sandbox.create();
    const began = now();
    const r = await sbx.run("echo before; sleep 30", { timeout: 0.4 });
    expect(now() - began).toBeLessThan(10);
    expect([r.timedOut, r.ok, r.stdout]).toEqual([true, false, "before\n"]);
    let err = await rejects(sbx.run("echo the reason >&2; exit 2", { check: true }), CommandError);
    expect(err.message).toContain("exited with code 2");
    expect(err.message).toContain("the reason");
    expect(err.result.exitCode).toBe(2);
    err = await rejects(sbx.run("sleep 30", { timeout: 0.3, check: true }), CommandError);
    expect(err.message).toContain("timed out");
    const failed = await rejects(sbx.run("true", { cwd: p("no-such-directory") }), BoxforkError);
    expect(failed.message).toContain("could not be started");
  });

  test("streaming", async () => {
    const sbx = await Sandbox.create();
    const seen: [string, string, number][] = [];
    const began = now();
    const r = await sbx.run("echo one; echo two >&2; sleep 1; echo thr€e; exit 5", {
      onStdout: (t) => seen.push(["out", t, now() - began]),
      onStderr: (t) => seen.push(["err", t, now() - began]),
    });
    expect([r.stdout, r.stderr, r.exitCode]).toEqual(["one\nthr€e\n", "two\n", 5]);
    expect(seen.filter((s) => s[0] === "out").map((s) => s[1]).join("")).toBe("one\nthr€e\n");
    expect(seen.filter((s) => s[0] === "err").map((s) => s[1]).join("")).toBe("two\n");
    // Output arrives while the command runs, not all at the end.
    expect(seen[0]![2]).toBeLessThan(0.7);
    expect(seen.at(-1)![2]).toBeGreaterThan(0.9);
    // One of the two callbacks is enough to stream.
    const got: string[] = [];
    expect((await sbx.run("echo x; echo y >&2", { onStderr: (t) => got.push(t) })).stdout).toBe("x\n");
    expect(got).toEqual(["y\n"]);
    expect((await sbx.run("sleep 30", { timeout: 0.3, onStdout: () => {} })).timedOut).toBe(true);
    await rejects(sbx.run("exit 1", { onStdout: () => {}, check: true }), CommandError);
  });

  test("a character split across two pieces of output", async () => {
    const sbx = await Sandbox.create();
    const got: string[] = [];
    // The two bytes of "é" are written half a second apart.
    const r = await sbx.run("printf 'caf\\303'; sleep 0.5; printf '\\251!'", { onStdout: (t) => got.push(t) });
    expect(r.stdout).toBe("café!");
    expect(got.join("")).toBe("café!");
  });
});

describe("files", () => {
  test("files", async () => {
    const sbx = await Sandbox.create();
    const f = p("files", "deep", "note.txt");
    expect(await sbx.files.write(f, "héllo\n")).toBe(7);
    expect(await sbx.files.read(f)).toBe("héllo\n");
    const blob = new Uint8Array(1024000).map((_, i) => i % 256); // 1 MB that is not text
    await sbx.files.write(p("files", "blob"), blob);
    expect(Buffer.compare(await sbx.files.readBytes(p("files", "blob")), blob)).toBe(0);
    await sbx.files.write(p("files", "empty"), "");
    expect(await sbx.files.read(p("files", "empty"))).toBe("");

    await sbx.files.write(p("files", "tool"), "#!/bin/sh\necho ran\n", { executable: true });
    expect((await sbx.run(p("files", "tool"))).stdout).toBe("ran\n");
    await sbx.files.write(p("files", "private"), "x", { mode: 0o600 });
    expect((await sbx.files.stat(p("files", "private"))).mode).toBe("0600");

    const entries = Object.fromEntries((await sbx.files.list(p("files"))).map((e) => [e.name, e]));
    expect(Object.keys(entries).sort()).toEqual(["blob", "deep", "empty", "private", "tool"]);
    expect([entries.deep!.type, entries.blob!.type, entries.blob!.size, entries.tool!.mode]).toEqual(["dir", "file", blob.length, "0755"]);
    near(entries.blob!.modifiedAt.getTime() / 1000, now(), 30);

    expect(await sbx.files.exists(f)).toBe(true);
    expect(await sbx.files.exists(p("files", "nope"))).toBe(false);
    await sbx.files.makeDir(p("files", "made", "inside"));
    expect((await sbx.files.stat(p("files", "made", "inside"))).type).toBe("dir");
    await sbx.files.rename(f, p("files", "moved.txt"));
    expect(await sbx.files.exists(f)).toBe(false);
    expect(await sbx.files.read(p("files", "moved.txt"))).toBe("héllo\n");
    await sbx.files.remove(p("files", "deep"));
    expect(await sbx.files.exists(p("files", "deep"))).toBe(false);
    await rejects(sbx.files.read(p("files", "nope")), NotFound);
    await rejects(sbx.files.read("relative/path"), APIError);
  });

  test("upload and download", async () => {
    const sbx = await Sandbox.create();
    const local = p("local-script.sh");
    writeFileSync(local, "#!/bin/sh\necho uploaded\n" + "# padding\n".repeat(200000)); // 2 MB
    chmodSync(local, 0o750);
    const size = statSync(local).size;
    expect(await sbx.files.upload(local, p("up", "script.sh"))).toBe(size);
    expect((await sbx.files.stat(p("up", "script.sh"))).mode).toBe("0750");
    expect((await sbx.run(p("up", "script.sh"))).stdout).toBe("uploaded\n");
    const back = p("back.sh");
    expect(await sbx.files.download(p("up", "script.sh"), back)).toBe(size);
    expect(Buffer.compare(readFileSync(local), readFileSync(back))).toBe(0);
    // A download that fails leaves nothing behind.
    const target = p("downloads");
    mkdirSync(target);
    await rejects(sbx.files.download(p("up", "nope"), join(target, "nope")), NotFound);
    expect(readdirSync(target)).toEqual([]);
  });

  test("a download cut short", async () => {
    // A daemon that promises 100 bytes and hangs up after 10.
    const liar = createServer((socket) => {
      socket.once("data", () => {
        socket.write("HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: 100\r\n\r\n" + "x".repeat(10));
        // The answer has begun before the line goes dead.
        setTimeout(() => socket.destroy(), 150);
      });
    });
    await new Promise<void>((ok) => liar.listen(0, "127.0.0.1", ok));
    try {
      const port = (liar.address() as AddressInfo).port;
      const real = await Sandbox.create();
      const { Connection } = await import("../src/http.ts");
      const broken = new Sandbox(await real.info(), new Connection({ url: `http://127.0.0.1:${port}`, apiKey: "abx_some_key_0000000000000" }));
      expect((await rejects(broken.files.readBytes("/any"), BoxforkError)).message).toContain("cut short");
      const target = p("cut-short");
      mkdirSync(target);
      expect((await rejects(broken.files.download("/any", join(target, "file")), BoxforkError)).message).toContain("cut short");
      // Neither the file nor a partial copy of it is left.
      expect(readdirSync(target)).toEqual([]);
    } finally {
      liar.close();
    }
  });

  test("exists does not hide a missing sandbox", async () => {
    const sbx = await Sandbox.create();
    await sbx.kill();
    await rejects(sbx.files.exists(p("anything")), NotFound);
  });

  test("exists takes only a missing file for a missing file", async () => {
    const sbx = await Sandbox.create();
    try {
      expect(await sbx.files.exists(p("no-such-file"))).toBe(false);
      for (const code of ["sandbox_not_found", "volume_not_found", "snapshot_not_found", ""]) {
        sbx.files.stat = async () => {
          throw new NotFound(404, code, "something else is missing");
        };
        await rejects(sbx.files.exists(p("anything")), NotFound);
      }
    } finally {
      await sbx.kill();
    }
  });
});

describe("lifecycle", () => {
  test("snapshot and fork", async () => {
    const sbx = await Sandbox.create({ metadata: { team: "a" } });
    const snap = await sbx.snapshot({ metadata: { why: "before the risky step" } });
    expect(snap.id.startsWith("snap_")).toBe(true);
    expect([snap.sandboxId, snap.metadata]).toEqual([sbx.id, { why: "before the risky step" }]);
    expect((await Snapshot.list()).map((s) => s.id)).toEqual([snap.id]);
    for (const start of [snap, snap.id]) { // the object or its id
      const child = await Sandbox.create({ snapshot: start });
      expect((await child.info()).snapshot).toBe(snap.id);
    }
    // A snapshot in use cannot be deleted.
    expect((await rejects(snap.delete(), APIError)).code).toBe("in_use");

    const copies = await sbx.fork(3, { timeout: 120 });
    expect(new Set([...copies.map((c) => c.id), sbx.id]).size).toBe(4);
    for (const c of copies) {
      const info = await c.info();
      expect(info.metadata).toEqual({ team: "a" });
      expect(info.expiresAt!.getTime() / 1000).toBeLessThan(now() + 121);
      expect((await c.run("echo in the copy")).stdout).toBe("in the copy\n");
    }
    expect((await sbx.fork()).length).toBe(1);
    await rejects(sbx.fork(10000), APIError);
    await rejects(Sandbox.create({ snapshot: "snap_nope" }), NotFound);
  });

  test("an image that keeps files in a volume", async () => {
    // What is written there is in no snapshot, and the sandbox and the snapshot both say so.
    const sbx = await Sandbox.create({ image: "postgres:17" });
    expect((await sbx.info()).unsavedPaths).toEqual(["/var/lib/postgresql/data"]);
    expect((await sbx.snapshot()).excludedPaths).toEqual(["/var/lib/postgresql/data"]);
    const refused = await rejects(Sandbox.create({ image: "postgres:17", suspendAfter: 60 }), APIError);
    expect(refused.message).toContain("cannot be suspended");
    const plain = await Sandbox.create();
    expect([(await plain.info()).unsavedPaths, (await plain.snapshot()).excludedPaths]).toEqual([[], []]);
    // Where a command starts, as the engine says: the image's working directory, / for one that names none.
    expect((await plain.info()).workdir).toBe("/");
  });

  test("volumes", async () => {
    expect(await Volume.list()).toEqual([]);
    const data = await Volume.create("data");
    expect([data.name, data.sandboxes, data.defaultPath]).toEqual(["data", [], ""]);
    near(data.createdAt.getTime() / 1000, now(), 10 * 366 * 86400);
    const taken = await rejects(Volume.create("data"), APIError);
    expect([taken.status, taken.code]).toEqual([409, "already_exists"]);
    expect((await rejects(Volume.create("Not A Name"), APIError)).code).toBe("invalid_request");

    // Mounted three ways: from the volume, as a plain object, and as written on a command line.
    await Volume.create("models");
    const sbx = await Sandbox.create({ volumes: [data.at("/data"), { name: "data", path: "/again", readOnly: true }, "models:/models:ro"] });
    const want = [
      { name: "data", path: "/again", readOnly: true }, { name: "data", path: "/data", readOnly: false },
      { name: "models", path: "/models", readOnly: true },
    ];
    expect((await sbx.info()).volumes).toEqual(want);
    expect((await (await Sandbox.connect(sbx.id)).info()).volumes).toEqual(want);
    expect((await Volume.list()).map((v) => [v.name, v.sandboxes])).toEqual([["data", [sbx.id]], ["models", [sbx.id]]]);
    // A snapshot leaves out what is on the volumes, and says so; a copy mounts the same volumes.
    expect((await sbx.snapshot()).excludedPaths).toEqual(["/again", "/data", "/models"]);
    const copy = (await sbx.fork())[0]!;
    expect((await copy.info()).volumes).toEqual(want);
    expect((await (await Sandbox.create()).info()).volumes).toEqual([]);

    const inUse = await rejects(data.delete(), APIError);
    expect([inUse.status, inUse.code]).toEqual([409, "in_use"]);
    expect(inUse.message).toContain(sbx.id);
    expect((await rejects(Sandbox.create({ volumes: ["nosuch:/x"] }), NotFound)).code).toBe("volume_not_found");
    expect((await rejects(Sandbox.create({ volumes: [data.at("relative")] }), APIError)).code).toBe("invalid_request");
    for (const bad of ["data", "data:", ":/data", "data:/data:readonly", "a:/b:ro:x"]) {
      await rejects(Sandbox.create({ volumes: [bad] }), TypeError);
    }
    expect(parseMount("a:/b:rw")).toEqual({ name: "a", path: "/b", readOnly: false });

    for (const info of await Sandbox.list()) await (await Sandbox.connect(info.id)).kill();
    await data.delete();
    await rejects(data.delete(), NotFound);
    expect((await Volume.list()).map((v) => v.name)).toEqual(["models"]);
  });

  test("gpus", async () => {
    expect((await gpus()).map((g) => [g.name, g.sandboxId, g.missing, g.suspect])).toEqual([["NVIDIA A100", "", false, false]]);
    const sbx = await Sandbox.create({ gpu: 1 });
    expect(sbx.gpus.map((g) => g.name)).toEqual(["NVIDIA A100"]);
    // The sandbox was asked which GPU it sees, and it is this one.
    expect((await sbx.info()).gpuVerified).toBe(true);
    expect((await (await Sandbox.create()).info()).gpuVerified).toBe(false);
    expect((await gpus()).map((g) => g.sandboxId)).toEqual([sbx.id]);
    await rejects(Sandbox.create({ gpu: 1 }), GPUUnavailable);
    // Each copy of a GPU sandbox wants a GPU of its own...
    await rejects(sbx.fork(1), GPUUnavailable);
    // ...unless the copies are asked for without one.
    expect((await sbx.fork(2, { gpu: 0 }))[0]!.gpus).toEqual([]);
    await sbx.kill();
    expect((await gpus()).map((g) => g.sandboxId)).toEqual([""]);
    expect((await Sandbox.create()).gpus).toEqual([]);
    expect((await hostInfo()).gpus).toBe(1);
    // A daemon whose sandboxes are containers reports nothing about the kernel: that is the
    // process isolation mode's alone.
    expect((await hostInfo()).kernel).toBeUndefined();
  });

  test("pause, timeout and kill", async () => {
    const sbx = await Sandbox.create({ timeout: 600 });
    await sbx.pause();
    let info = await sbx.info();
    expect([info.state, info.expiresAt]).toEqual(["paused", undefined]);
    expect((await rejects(sbx.run("true"), APIError)).code).toBe("sandbox_paused");
    await sbx.resume();
    expect((await sbx.run("true")).ok).toBe(true);
    await sbx.setTimeout(3600);
    near((await sbx.info()).expiresAt!.getTime() / 1000, now() + 3600);
    await sbx.setTimeout(0);
    info = await sbx.info();
    expect(info.expiresAt).toBeUndefined();

    expect(await sbx.kill()).toBe(true);
    expect(await sbx.kill()).toBe(false); // already gone: said, not thrown
    await rejects(sbx.run("true"), NotFound);
    await rejects(Sandbox.connect(sbx.id), NotFound);
  });

  test("await using removes the sandbox", async () => {
    {
      await using sbx = await Sandbox.create();
      expect((await sbx.run("true")).ok).toBe(true);
    }
    expect(await Sandbox.list()).toEqual([]);
  });

  test("connection errors", async () => {
    await rejects(Sandbox.list({ apiKey: "abx_not_the_key_0000000000" }), Unauthorized);
    const down = await rejects(Sandbox.list({ url: "http://127.0.0.1:1" }), DaemonUnreachable);
    expect(down.message).toContain("boxfork serve");
    await rejects(Sandbox.list({ url: "ftp://example.com" }), BoxforkError);
  });

  test("where the key comes from", async () => {
    const { Connection, DEFAULT_URL } = await import("../src/http.ts");
    const saved = { url: process.env.BOXFORK_URL, key: process.env.BOXFORK_API_KEY };
    const home = p("keyhome");
    mkdirSync(home, { recursive: true });
    delete process.env.BOXFORK_URL;
    delete process.env.BOXFORK_API_KEY;
    process.env.BOXFORK_DATA_DIR = home;
    try {
      expect(() => new Connection()).toThrow("BOXFORK_API_KEY");
      writeFileSync(join(home, "api-key"), "abx_from_the_file_00000000\n");
      let conn = new Connection();
      expect([conn.url, conn.apiKey]).toEqual([DEFAULT_URL, "abx_from_the_file_00000000"]);
      // The local daemon's key is never sent to another machine.
      expect(() => new Connection({ url: "https://sandboxes.example.com" })).toThrow(BoxforkError);
      process.env.BOXFORK_API_KEY = "abx_from_the_environment_0";
      conn = new Connection({ url: "sandboxes.example.com:7070/" });
      expect([conn.url, conn.apiKey]).toEqual(["http://sandboxes.example.com:7070", "abx_from_the_environment_0"]);
      expect(new Connection({ apiKey: "abx_passed_in_000000000000" }).apiKey).toBe("abx_passed_in_000000000000");
    } finally {
      delete process.env.BOXFORK_DATA_DIR;
      process.env.BOXFORK_URL = saved.url;
      process.env.BOXFORK_API_KEY = saved.key;
    }
  });
});

describe("reset", () => {
  test("a reset keeps the id", async () => {
    const sbx = await Sandbox.create({ timeout: 600, metadata: { run: "1" } });
    const expires = (await sbx.info()).expiresAt!.getTime();
    const snap = await sbx.snapshot();
    for (const to of [snap, snap.id]) { // the object or its id
      await sbx.reset(to, { env: { EPISODE: "2" } });
      const info = await sbx.info();
      expect([info.id, info.snapshot, info.metadata, info.state, info.expiresAt!.getTime()])
        .toEqual([sbx.id, snap.id, { run: "1" }, "running", expires]);
      expect((await sbx.run("echo after")).stdout).toBe("after\n");
    }
    expect((await rejects(sbx.reset("snap_nope"), NotFound)).code).toBe("snapshot_not_found");
  });

  test("a command under way is told", async () => {
    const sbx = await Sandbox.create();
    const snap = await sbx.snapshot();
    const plain = sbx.run(`touch ${p("ts-plain")}; sleep 30`).catch((e: unknown) => e);
    const streamed = sbx.run(`touch ${p("ts-streamed")}; sleep 30`, { onStdout: () => {} }).catch((e: unknown) => e);
    for (const name of ["ts-plain", "ts-streamed"]) {
      for (let i = 0; i < 500 && !existsSync(p(name)); i++) await Bun.sleep(10);
    }
    await sbx.reset(snap);
    for (const got of [await plain, await streamed]) {
      expect(got).toBeInstanceOf(SandboxReset);
      expect((got as SandboxReset).code).toBe("sandbox_reset");
    }
  });
});

describe("toolkit", () => {
  const kits: Toolkit[] = [];
  const kit = (options = {}) => {
    const k = new Toolkit(options);
    kits.push(k);
    return k;
  };
  afterEach(async () => {
    for (const k of kits.splice(0)) await k.close();
  });
  const data = (r: { data: unknown }) => r.data as Record<string, unknown>;

  test("definitions in each shape", async () => {
    const k = kit();
    const raw = await k.tools("raw");
    const names = raw.map((t) => String(t.name));
    expect(names).toEqual(["sandbox_create", "sandbox_exec", "sandbox_read_file", "sandbox_write_file", "sandbox_snapshot", "sandbox_fork", "sandbox_reset", "sandbox_list", "sandbox_kill", "gpu_list"]);
    const schema = raw[1]!.input_schema as Record<string, unknown>;
    expect([schema.type, schema.required]).toEqual(["object", ["command"]]);

    const openai = await k.tools();
    expect(openai).toEqual(await k.tools("openai"));
    expect(openai.map((t) => (t.function as { name: string }).name)).toEqual(names);
    expect(Object.keys(openai[1]!).sort()).toEqual(["function", "type"]);
    expect(openai[1]).toEqual({ type: "function", function: { name: "sandbox_exec", description: raw[1]!.description, parameters: schema } });

    const responses = await k.tools("openai-responses");
    expect(Object.keys(responses[1]!).sort()).toEqual(["description", "name", "parameters", "type"]);
    expect(responses[1]!.parameters).toEqual(schema);
    const anthropic = await k.tools("anthropic");
    expect(Object.keys(anthropic[1]!).sort()).toEqual(["description", "input_schema", "name"]);
    expect(anthropic[1]!.input_schema).toEqual(schema);
    const gemini = await k.tools("gemini");
    expect(Object.keys(gemini[1]!).sort()).toEqual(["description", "name", "parameters"]);
    expect(JSON.stringify(gemini)).not.toContain("additionalProperties");
    expect((gemini[1]!.parameters as { properties: unknown }).properties).toEqual(schema.properties);
    // The daemon's own copy is not changed by handing out a variant.
    expect(JSON.stringify((await k.tools("raw"))[1])).toContain("additionalProperties");
    await rejects(k.tools("cobol" as never), BoxforkError);
    // Asking for definitions starts nothing.
    expect(await Sandbox.list()).toEqual([]);
  });

  test("a sandbox of its own", async () => {
    const k = kit({ image: "python:3.12", gpu: 1, idleTimeout: 900 });
    const f = p("kit", "note.txt");
    const first = await k.runTool("sandbox_write_file", { path: f, content: "kept" });
    expect(first.isError).toBe(false);
    const [info] = await Sandbox.list();
    expect(first.text).toContain(info!.id);
    expect(first.text).toContain("started for this session");
    expect([info!.image, info!.gpus.length]).toEqual(["python:3.12", 1]);
    near(info!.expiresAt!.getTime() / 1000, now() + 900);

    const second = await k.runTool("sandbox_exec", { command: "cat " + f });
    expect(second.text).toContain("kept");
    expect(second.text).not.toContain("started for this session");
    expect([data(second).exit_code, data(second).stdout, data(second).sandbox_id]).toEqual([0, "kept", info!.id]);
    expect((await Sandbox.list()).length).toBe(1);
    expect(k.sandboxes).toEqual([info!.id]);
  });

  test("calls as each API returns them", async () => {
    const k = kit();
    // Chat Completions: the arguments are JSON text.
    let r = await k.runToolCall({ id: "call_1", type: "function", function: { name: "sandbox_exec", arguments: '{"command": "echo chat"}' } });
    expect(r.text).toContain("chat");
    expect(r.asOpenAIMessage()).toEqual({ role: "tool", tool_call_id: "call_1", content: r.text });
    // Responses.
    r = await k.runToolCall({ type: "function_call", call_id: "fc_1", id: "item_9", name: "sandbox_exec", arguments: '{"command": "echo responses"}' });
    expect([r.callId, r.text.includes("responses")]).toEqual(["fc_1", true]);
    // Messages: the arguments are already an object.
    r = await k.runToolCall({ type: "tool_use", id: "toolu_1", name: "sandbox_exec", input: { command: "exit 3" } });
    expect(r.asAnthropicBlock()).toEqual({ type: "tool_result", tool_use_id: "toolu_1", content: r.text, is_error: false });
    expect(r.text).toContain("exit code: 3");
    // Gemini.
    r = await k.runToolCall({ name: "sandbox_exec", args: { command: "echo gemini" } });
    expect([r.callId, r.text.includes("gemini")]).toEqual(["", true]);
    // A tool with no arguments at all.
    for (const empty of [{ name: "sandbox_list" }, { function: { name: "sandbox_list", arguments: "" } }, { function: { name: "sandbox_list", arguments: "{}" } }, { name: "sandbox_list", input: {} }]) {
      expect((await k.runToolCall(empty)).isError).toBe(false);
    }
    expect((await Sandbox.list()).length).toBe(1);
  });

  test("a model's mistakes come back as text for it", async () => {
    const k = kit();
    const cases: [() => Promise<{ isError: boolean; code: string; text: string }>, string, string][] = [
      [() => k.runTool("sandbox_exec", '{"command": "ls"'), "invalid_request", "not valid JSON"],
      [() => k.runTool("sandbox_exec", "[1, 2]"), "invalid_request", "JSON object"],
      [() => k.runTool("sandbox_exec", { comand: "ls" }), "invalid_request", "comand"],
      [() => k.runTool("sandbox_teleport", {}), "unknown_tool", "sandbox_exec"],
      [() => k.runToolCall({ id: "x" }), "invalid_request", "names no tool"],
      [() => k.runTool("sandbox_exec", { sandbox_id: "sbx_nope", command: "ls" }), "sandbox_not_found", "sandbox_list"],
      [() => k.runTool("sandbox_create", { gpu: 7 }), "gpu_unavailable", "GPU"],
    ];
    for (const [call, code, say] of cases) {
      const r = await call();
      expect([r.isError, r.code]).toEqual([true, code]);
      expect(r.text).toContain(say);
    }
    // A sandbox the model named that is gone is not replaced by guesswork.
    expect((await Sandbox.list()).length).toBe(1);
  });

  test("no daemon", async () => {
    const k = new Toolkit({ url: "http://127.0.0.1:1", apiKey: "abx_some_key_0000000000000" });
    const r = await k.runTool("sandbox_exec", { command: "true" });
    expect([r.isError, r.code]).toEqual([true, "unreachable"]);
    expect(r.text).toContain("boxfork serve");
    await k.close(); // nothing to remove, nothing thrown
  });

  test("the cap", async () => {
    const k = kit({ maxSandboxes: 3 });
    expect((await k.runTool("sandbox_exec", { command: "true" })).isError).toBe(false); // its own: 1
    expect((await k.runTool("sandbox_create", {})).isError).toBe(false); // 2
    const r = await k.runTool("sandbox_fork", { count: 2 });
    expect([r.isError, r.code]).toEqual([true, "limit_reached"]);
    expect(r.text).toContain("at most 3");
    expect((await k.runTool("sandbox_fork", {})).isError).toBe(false); // 3
    expect((await k.runTool("sandbox_create", {})).isError).toBe(true);
    expect((await Sandbox.list()).length).toBe(3);
    await k.runTool("sandbox_kill", { sandbox_id: k.sandboxes[0] });
    expect((await k.runTool("sandbox_create", {})).isError).toBe(false);
  });

  test("sandboxes live while used", async () => {
    const k = kit({ idleTimeout: 900 });
    const left = async (id: string) => (await (await Sandbox.connect(id)).info()).expiresAt!.getTime() / 1000 - now();
    await k.runTool("sandbox_exec", { command: "true" });
    const own = k.sandboxes[0]!;
    await (await Sandbox.connect(own)).setTimeout(60); // as if 14 minutes had passed
    await k.runTool("sandbox_exec", { command: "true" });
    near(await left(own), 900);

    const made = data(await k.runTool("sandbox_create", {})).id as string;
    near(await left(made), 900);
    await (await Sandbox.connect(made)).setTimeout(60);
    await k.runTool("sandbox_exec", { sandbox_id: made, command: "true" });
    near(await left(made), 900);

    // A timeout the model chose is its choice: it is not overruled.
    const chosen = data(await k.runTool("sandbox_create", { timeout_seconds: 60 })).id as string;
    await k.runTool("sandbox_exec", { sandbox_id: chosen, command: "true" });
    expect(await left(chosen)).toBeLessThan(61);
    // Nor is a sandbox the toolkit did not start.
    const outside = await Sandbox.create({ timeout: 60 });
    await k.runTool("sandbox_exec", { sandbox_id: outside.id, command: "true" });
    expect(await left(outside.id)).toBeLessThan(61);
  });

  test("a sandbox that expired is replaced and said so", async () => {
    const k = kit();
    await k.runTool("sandbox_exec", { command: "true" });
    const old = k.sandboxes[0]!;
    await (await Sandbox.connect(old)).kill();
    const r = await k.runTool("sandbox_exec", { command: "echo still works" });
    expect(r.isError).toBe(false);
    const [fresh] = k.sandboxes;
    expect(fresh).not.toBe(old);
    for (const say of [old, fresh!, "Files from before are gone", "still works"]) expect(r.text).toContain(say);
  });

  test("close", async () => {
    const outside = await Sandbox.create();
    const k = new Toolkit();
    await k.runTool("sandbox_exec", { command: "true" });
    await k.runTool("sandbox_create", { gpu: 1 });
    await k.runTool("sandbox_fork", { count: 2 });
    await k.runTool("sandbox_kill", { sandbox_id: k.sandboxes[0] });
    expect((await Sandbox.list()).length).toBe(4);
    await k.close();
    // What the toolkit started is gone, the GPU is free, the rest is not touched.
    expect((await Sandbox.list()).map((s) => s.id)).toEqual([outside.id]);
    expect((await gpus())[0]!.sandboxId).toBe("");
    expect(k.sandboxes).toEqual([]);

    let kept = "";
    {
      await using keeper = new Toolkit({ keep: true });
      await keeper.runTool("sandbox_exec", { command: "true" });
      kept = keeper.sandboxes[0]!;
    }
    expect((await Sandbox.list()).map((s) => s.id)).toContain(kept);
  });

  test("a cleanup that fails is said", async () => {
    const { Connection } = await import("../src/http.ts");
    const k = new Toolkit();
    await k.runTool("sandbox_exec", { command: "true" });
    await k.runTool("sandbox_create", {});
    const ids = [...k.sandboxes].sort();
    const inner = k as unknown as { connection: InstanceType<typeof Connection> };
    const real = inner.connection;
    inner.connection = new Connection({ url: "http://127.0.0.1:1", apiKey: "abx_some_key_0000000000000" });
    const err = await rejects(k.close(), BoxforkError);
    for (const id of ids) expect(err.message).toContain(id);
    expect(err.message).toContain("left to expire");
    // They are still known, so closing again once the daemon is back removes them.
    expect([...k.sandboxes].sort()).toEqual(ids);
    inner.connection = real;
    await k.close();
    expect(k.sandboxes).toEqual([]);
    expect(await Sandbox.list()).toEqual([]);
  });

  test("two first calls at once share one sandbox", async () => {
    const k = kit();
    const results = await Promise.all([0, 1, 2, 3, 4, 5].map((n) => k.runTool("sandbox_exec", { command: `echo ${n}` })));
    expect(results.map((r) => r.isError)).toEqual([false, false, false, false, false, false]);
    // Exactly one of them is told the sandbox is new.
    expect(results.filter((r) => r.text.includes("started for this session")).length).toBe(1);
    expect((await Sandbox.list()).length).toBe(1);
  });

  test("code blocks for models without tool calling", async () => {
    const k = kit();
    const reply = "Here is the plan.\n\n```sh\necho from the shell\nexit 4\n```\n\nIt should print:\n\n" +
      '```\nfrom the shell\n```\n\nand a table:\n\n```json\n{"not": "code"}\n```\n\n' +
      '```bash title="second"\necho again $((6*7))\n```\n';
    const out = (await k.runCodeBlocks(reply, { workdir: p("blocks") }))!;
    expect(out.split("[block").length - 1).toBe(2);
    expect(out).toContain("[block 1, sh]\nexit code: 4\nstdout:\nfrom the shell");
    expect(out).toContain("again 42");
    expect(out).not.toContain('"not"');
    // Nothing to run is undefined, and starts nothing.
    const other = kit();
    expect(await other.runCodeBlocks("No code here.\n\n```\njust output\n```\n")).toBeUndefined();
    expect(await other.runCodeBlocks("```python\n\n```")).toBeUndefined();
    expect(other.sandboxes).toEqual([]);
  });

  test("a whole conversation with a scripted model", async () => {
    // The loop a developer writes, with a stand-in for the model.
    const k = kit();
    const f = p("loop", "answer.txt");
    const script = [
      [{ id: "c1", type: "function", function: { name: "sandbox_write_file", arguments: JSON.stringify({ path: f, content: "6 * 7\n" }) } }],
      [
        { id: "c2", type: "function", function: { name: "sandbox_exec", arguments: JSON.stringify({ command: `echo $(( $(cat ${f}) ))` }) } },
        { id: "c3", type: "function", function: { name: "gpu_list", arguments: "{}" } },
      ],
      [],
    ];
    const messages: Record<string, unknown>[] = [{ role: "user", content: "What is six times seven? Use the sandbox." }];
    expect((await k.tools("openai")).length).toBe(10);
    for (const calls of script) {
      messages.push({ role: "assistant", tool_calls: calls });
      for (const call of calls) messages.push((await k.runToolCall(call)).asOpenAIMessage());
    }
    const toolMessages = messages.filter((m) => m.role === "tool");
    expect(toolMessages.map((m) => m.tool_call_id)).toEqual(["c1", "c2", "c3"]);
    expect(toolMessages[1]!.content).toContain("42");
    expect(toolMessages[2]!.content).toContain("NVIDIA A100");
    expect((await Sandbox.list()).length).toBe(1);
    expect(existsSync(f)).toBe(true);
  });
});

// A server of this machine that records each request's first line and
// whether a key came with it, and answers every one the same way.
async function listener(status = 200, headers: string[] = [], body = '{"sandboxes": []}') {
  const heard: [string, boolean][] = [];
  const srv = createServer((socket) => {
    socket.once("data", (data) => {
      const lines = data.toString("latin1").split("\r\n");
      heard.push([lines[0] ?? "", lines.some((l) => l.toLowerCase().startsWith("authorization:"))]);
      socket.end(`HTTP/1.1 ${status} X\r\nContent-Type: application/json\r\nConnection: close\r\n` +
        headers.map((h) => h + "\r\n").join("") + `Content-Length: ${Buffer.byteLength(body)}\r\n\r\n${body}`);
    });
    socket.on("error", () => {});
  });
  await new Promise<void>((ok) => srv.listen(0, "127.0.0.1", ok));
  return { heard, url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`, close: () => srv.close() };
}

const PROXY_NAMES = ["http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY", "NODE_USE_ENV_PROXY", "NODE_OPTIONS"];

describe("the key goes nowhere else", () => {
  // One use of the SDK in a program of its own, as the runtimes read their
  // proxy settings when they start.
  const program = `
    const sdk = await import(process.argv[2]);
    if (process.env.BOXFORK_TEST_UNSETS) for (const name of ["http_proxy", "HTTP_PROXY"]) delete process.env[name];
    try {
      const sbx = await sdk.Sandbox.create();
      const r = await sbx.run("echo direct", { onStdout() {} });
      await sbx.kill();
      console.log(JSON.stringify({ ok: r.stdout }));
    } catch (e) {
      console.log(JSON.stringify({ error: e.message, kind: e.constructor.name }));
    }`;
  let built = "";

  async function inItsOwnProgram(runtime: "bun" | "node", env: Record<string, string>): Promise<{ ok?: string; error?: string; kind?: string }> {
    const script = p(`proxied-${runtime}.mjs`);
    writeFileSync(script, program);
    if (runtime === "node" && !built) {
      built = p("built-sdk");
      const tsc = spawn(process.execPath, ["x", "tsc", "-p", join(import.meta.dir, "..", "tsconfig.json"), "--outDir", built], { cwd: join(import.meta.dir, "..") });
      const status = await new Promise<number | null>((ok) => tsc.once("close", ok));
      expect(status).toBe(0);
    }
    const sdk = runtime === "bun" ? join(import.meta.dir, "..", "src", "index.ts") : join(built, "index.js");
    const clean = Object.fromEntries(Object.entries(process.env).filter(([name]) => !PROXY_NAMES.includes(name)));
    const child = spawn(runtime === "bun" ? process.execPath : "node", [script, sdk], { env: { ...clean, ...env } });
    let out = "";
    let err = "";
    child.stdout.on("data", (d) => (out += d));
    child.stderr.on("data", (d) => (err += d));
    await new Promise((ok) => child.once("close", ok));
    try {
      return JSON.parse(out);
    } catch {
      throw new Error(`the ${runtime} program printed ${JSON.stringify(out)} and ${JSON.stringify(err)}`);
    }
  }

  test("a local daemon is not reached through a proxy", async () => {
    const proxy = await listener();
    try {
      const set = { http_proxy: proxy.url, HTTP_PROXY: proxy.url };
      // Bun follows a proxy named in the environment and offers no way
      // around it for one request, so the SDK sends nothing and says what to set.
      let r = await inItsOwnProgram("bun", set);
      expect(r.kind).toBe("BoxforkError");
      expect(r.error).toContain("NO_PROXY");
      expect(r.error).toContain("Nothing was sent");
      // With the daemon's host exempt, Bun goes there directly, and so does the SDK.
      expect(await inItsOwnProgram("bun", { ...set, NO_PROXY: "example.com, 127.0.0.1" })).toEqual({ ok: "direct\n" });
      // An exemption only counts if the runtime will act on it: one variable
      // exempting the host and the other not is no exemption.
      r = await inItsOwnProgram("bun", { ...set, NO_PROXY: "127.0.0.1", no_proxy: "example.com" });
      expect(r.error).toContain("NO_PROXY");
      // A program that drops the proxy from its own environment once it is
      // running has not changed what the runtime read when it started.
      r = await inItsOwnProgram("bun", { ...set, BOXFORK_TEST_UNSETS: "1" });
      expect(r.error).toContain("NO_PROXY");
      // Plain Node pays a proxy in the environment no attention: nothing to refuse.
      expect(await inItsOwnProgram("node", set)).toEqual({ ok: "direct\n" });
      // Told to follow it, Node is as Bun.
      for (const told of [{ NODE_USE_ENV_PROXY: "1" }, { NODE_OPTIONS: "--use-env-proxy" }] as Record<string, string>[]) {
        r = await inItsOwnProgram("node", { ...set, ...told });
        expect([told, r.kind]).toEqual([told, "BoxforkError"]);
        expect(r.error).toContain("NO_PROXY");
        expect(await inItsOwnProgram("node", { ...set, ...told, no_proxy: "127.0.0.1" })).toEqual({ ok: "direct\n" });
      }
      // A proxy for another scheme is not in the way.
      expect(await inItsOwnProgram("bun", { https_proxy: proxy.url, HTTPS_PROXY: proxy.url, all_proxy: proxy.url })).toEqual({ ok: "direct\n" });
      expect(proxy.heard).toEqual([]);
    } finally {
      proxy.close();
    }
  }, 120_000);

  test("which hosts count as exempt", async () => {
    // Set after the program started, a proxy is not one Bun follows, but the
    // SDK does not rely on that: it goes by what the environment says now too.
    const proxy = await listener();
    const saved = Object.fromEntries(PROXY_NAMES.map((name) => [name, process.env[name]]));
    const port = new URL(process.env.BOXFORK_URL!).port;
    try {
      for (const [env, url, works] of [
        [{}, "", false],
        [{ NO_PROXY: "127.0.0.1" }, "", true],
        [{ no_proxy: "127.0.0.1" }, "", true],
        [{ NO_PROXY: `EXAMPLE.com , 127.0.0.1:${port}` }, "", true],
        [{ NO_PROXY: "*" }, "", true],
        [{ NO_PROXY: "localhost" }, "", false],
        [{ NO_PROXY: "127.0.0.1:1" }, "", false],
        [{ NO_PROXY: "27.0.0.1,.0.0.1,127.0.0" }, "", false],
        [{ NO_PROXY: "127.0.0.1", no_proxy: "localhost" }, "", false],
        [{ NO_PROXY: "LocalHost" }, `http://localhost:${port}`, true],
        [{ NO_PROXY: "127.0.0.1" }, `http://localhost:${port}`, false],
      ] as [Record<string, string>, string, boolean][]) {
        for (const name of PROXY_NAMES) delete process.env[name];
        Object.assign(process.env, { http_proxy: proxy.url }, env);
        const listing = Sandbox.list(url ? { url } : {});
        if (works) expect([env, await listing]).toEqual([env, []]);
        else expect([env, (await rejects(listing, BoxforkError)).message.includes("NO_PROXY")]).toEqual([env, true]);
      }
      expect(proxy.heard).toEqual([]);
      // A daemon elsewhere is reached as the environment says: only the local case is special.
      for (const name of PROXY_NAMES) delete process.env[name];
      process.env.http_proxy = proxy.url;
      const { Connection } = await import("../src/http.ts");
      const far = new Connection({ url: "http://sandboxes.example.com:7070", apiKey: "abx_some_key_0000000000000" });
      const refused = await far.open("GET", "/v1/sandboxes").then(() => "sent", (e) => (e as Error).message);
      expect(refused).not.toContain("NO_PROXY");
    } finally {
      for (const name of PROXY_NAMES) {
        if (saved[name] === undefined) delete process.env[name];
        else process.env[name] = saved[name];
      }
      proxy.close();
    }
  });

  test("the key does not follow a redirect", async () => {
    const { Connection } = await import("../src/http.ts");
    const elsewhere = await listener();
    try {
      for (const status of [301, 302, 303, 307, 308]) {
        const notTheDaemon = await listener(status, [`Location: ${elsewhere.url}/v1/sandboxes`], "");
        try {
          const conn = new Connection({ url: notTheDaemon.url, apiKey: "abx_some_key_0000000000000" });
          for (const call of [
            () => conn.call("GET", "/v1/sandboxes"),
            () => conn.call("POST", "/v1/tools/sandbox_list", undefined, {}),
            () => conn.open("PUT", "/v1/sandboxes/sbx_1/files", { path: "/f" }, { bytes: new Uint8Array([120]), length: 1 }),
          ]) {
            const e = await rejects(call(), APIError);
            expect([e.status, e.code]).toEqual([status, "http_error"]);
            for (const say of ["redirect", elsewhere.url, "not followed"]) expect(e.message).toContain(say);
          }
          expect(notTheDaemon.heard.length).toBe(3);
        } finally {
          notTheDaemon.close();
        }
      }
      expect(elsewhere.heard).toEqual([]);
    } finally {
      elsewhere.close();
    }
  });

  test("the key is not shown when things are printed", async () => {
    const { Connection } = await import("../src/http.ts");
    const { inspect } = await import("node:util");
    const key = process.env.BOXFORK_API_KEY!;
    const sbx = await Sandbox.create();
    const snap = await sbx.snapshot();
    const kit = new Toolkit();
    await kit.runTool("sandbox_list");
    try {
      // Everything reachable is written out; an object met a second time is named, not followed.
      const all = (thing: unknown) => {
        const met = new WeakSet<object>();
        return JSON.stringify(thing, (_key, value) => {
          if (value && typeof value === "object") {
            if (met.has(value)) return "(met before)";
            met.add(value);
          }
          return value;
        }) ?? "";
      };
      for (const thing of [new Connection(), sbx, snap, kit, sbx.files, sbx.commands, [sbx, { kit }]]) {
        for (const shown of [
          all(thing), inspect(thing, { depth: 20, showHidden: true }), Bun.inspect(thing), String(thing),
          Object.entries(thing as object).map(([k, v]) => k + String(v)).join(),
        ]) {
          expect(shown).not.toContain(key);
        }
      }
      // It is still there for the one who asks for it by name.
      expect(new Connection().apiKey).toBe(key);
    } finally {
      await kit.close();
    }
  });
});

describe("bytes and modes", () => {
  test("input that is not text", async () => {
    const sbx = await Sandbox.create();
    const raw = new Uint8Array(1024).map((_, i) => i % 256);
    const got = p("stdin.bin");
    expect((await sbx.run(["sh", "-c", 'cat > "$0"', got], { stdin: raw })).ok).toBe(true);
    expect(new Uint8Array(readFileSync(got))).toEqual(raw);
    // A view into a larger buffer sends only what it shows.
    const view = new Uint8Array(new Uint8Array([9, 9, 0, 255, 128, 9]).buffer, 2, 3);
    expect((await sbx.run(["sh", "-c", 'cat > "$0"', got], { stdin: view, onStdout() {} })).ok).toBe(true);
    expect([...readFileSync(got)]).toEqual([0, 255, 128]);
    // No bytes at all is still input: the command sees its end.
    const r = await sbx.run("cat; echo done", { stdin: new Uint8Array(0), timeout: 20 });
    expect([r.stdout, r.timedOut]).toEqual(["done\n", false]);
    expect((await sbx.run("cat", { stdin: "text still works" })).stdout).toBe("text still works");
  });

  test("a download keeps the file's mode", async () => {
    const sbx = await Sandbox.create();
    const old = process.umask(0o022);
    try {
      const folder = p("modes");
      mkdirSync(folder, { recursive: true });
      for (const [name, mode] of [["run.sh", 0o755], ["private", 0o600], ["shared", 0o666]] as [string, number][]) {
        await sbx.files.write(join(folder, "in-" + name), "#!/bin/sh\necho ran\n", { mode });
        await sbx.files.download(join(folder, "in-" + name), join(folder, "out-" + name));
        expect([name, (statSync(join(folder, "out-" + name)).mode & 0o777).toString(8)]).toEqual([name, (mode & ~0o022).toString(8)]);
      }
      const ran = spawn(join(folder, "out-run.sh"));
      let out = "";
      ran.stdout.on("data", (d) => (out += d));
      await new Promise((ok) => ran.once("close", ok));
      expect(out).toBe("ran\n");
      // Over a file that is there, the copy has the source's mode too.
      await sbx.files.download(join(folder, "in-private"), join(folder, "out-run.sh"));
      expect((statSync(join(folder, "out-run.sh")).mode & 0o777).toString(8)).toBe("600");
      expect(readdirSync(folder).filter((n) => n.startsWith(".boxfork-download-"))).toEqual([]);
    } finally {
      process.umask(old);
    }
  });

  test("a streamed command that never stops printing", async () => {
    const sbx = await Sandbox.create();
    const seen = { out: 0, err: 0 };
    // 6 MiB on each stream: the callbacks get all of it, the result the
    // first 4 MiB and the news that there was more.
    // One byte goes first, on its own, so that the cut does not fall where
    // one piece of output ends and the next begins.
    const cmd = "printf x; sleep 0.3; head -c 6291455 /dev/zero | tr '\\0' a; head -c 6291456 /dev/zero | tr '\\0' b >&2";
    let r = await sbx.run(cmd, { onStdout: (t) => { seen.out += t.length; }, onStderr: (t) => { seen.err += t.length; } });
    expect(seen).toEqual({ out: 6 << 20, err: 6 << 20 });
    expect([r.stdout.length, r.stderr.length, r.truncated, r.exitCode]).toEqual([4 << 20, 4 << 20, true, 0]);
    expect([/^xa+$/.test(r.stdout), /^b+$/.test(r.stderr)]).toEqual([true, true]);
    // Under the limit nothing is cut and nothing is said to be.
    r = await sbx.run("head -c 1048576 /dev/zero | tr '\\0' a", { onStdout() {} });
    expect([r.stdout.length, r.truncated]).toEqual([1 << 20, false]);
  });
});

describe("toolkit rules", () => {
  const kits: Toolkit[] = [];
  const kit = (options: ConstructorParameters<typeof Toolkit>[0] = {}) => {
    const k = new Toolkit(options);
    kits.push(k);
    return k;
  };
  afterEach(async () => {
    for (const k of kits.splice(0)) await k.close();
  });
  const left = async (id: string) => (await (await Sandbox.connect(id)).info()).expiresAt!.getTime() / 1000 - now();

  test("the cap holds for calls made at once", async () => {
    let k = kit({ maxSandboxes: 2 });
    let results = await Promise.all(Array.from({ length: 8 }, () => k.runTool("sandbox_create", {})));
    expect(results.map((r) => r.code).sort()).toEqual(["", "", ...Array(6).fill("limit_reached")]);
    expect([(await Sandbox.list()).length, k.sandboxes.length]).toEqual([2, 2]);

    // The same for the toolkit's own sandbox and forks of it.
    k = kit({ maxSandboxes: 3 });
    results = await Promise.all(Array.from({ length: 6 }, () => k.runTool("sandbox_fork", { count: 2 })));
    expect(results.filter((r) => !r.isError).length).toBe(1);
    expect(k.sandboxes.length).toBe(3);
  });

  test("a call that fails takes no room", async () => {
    const k = kit({ maxSandboxes: 1 });
    for (let i = 0; i < 3; i++) {
      for (const args of [{ image: "no/such:image" }, { cpus: "many" }, { gpu: 7 }]) {
        const r = await k.runTool("sandbox_create", args);
        expect([r.isError, r.code === "limit_reached"]).toEqual([true, false]);
      }
    }
    expect((await k.runTool("sandbox_create", {})).isError).toBe(false);
    expect((await k.runTool("sandbox_create", {})).code).toBe("limit_reached");
  });

  test("the cap cannot be spelt around", async () => {
    const k = kit({ maxSandboxes: 3 });
    await k.runTool("sandbox_exec", { command: "true" });
    for (const args of [{ Count: 6 }, { COUNT: 6 }, { count: 2.5 }, { count: "6" }, '{"count": 2, "Count": 6}']) {
      expect([args, (await k.runTool("sandbox_fork", args)).isError]).toEqual([args, true]);
    }
    expect((await Sandbox.list()).length).toBe(1);
    expect((await k.runTool("sandbox_fork", { count: 2 })).isError).toBe(false); // the refusals took no room
  });

  test("a name that is no tool's is sent nowhere", async () => {
    const definitions = await kit().tools("raw");
    const other = await listener(200, [], JSON.stringify({ text: "ran", tools: definitions }));
    try {
      const k = new Toolkit({ url: other.url, apiKey: "abx_some_key_0000000000000" });
      await k.tools();
      other.heard.length = 0;
      for (const name of ["sandbox_list?x=1", "sandbox_list/../../sandboxes", "sandbox list", "sandbox_lïst", "", "../gpus", 7, null, undefined]) {
        const r = await k.runTool(name as string, {}); // never throws, whatever the name
        expect([name, r.isError, r.code]).toEqual([name, true, "unknown_tool"]);
        expect(r.text).toContain("sandbox_exec");
      }
      expect(other.heard).toEqual([]);
      expect((await k.runTool("sandbox_list")).text).toBe("ran");
      expect(other.heard).toEqual([["POST /v1/tools/sandbox_list HTTP/1.1", true]]);
    } finally {
      other.close();
    }
  });

  test("a sandbox_id that is not one", async () => {
    const k = kit();
    for (const id of [123, ["sbx_1"], true, 0, false, {}]) {
      const r = await k.runTool("sandbox_exec", { sandbox_id: id, command: "echo ran" });
      expect([id, r.isError, r.text.includes("sandbox_id")]).toEqual([id, true, true]);
    }
    // Not replaced with the toolkit's own sandbox, and none was started.
    expect(await Sandbox.list()).toEqual([]);
    for (const id of [null, "", undefined]) {
      expect((await k.runTool("sandbox_exec", { sandbox_id: id, command: "echo ran" })).text).toContain("ran");
    }
    expect((await Sandbox.list()).length).toBe(1);
  });

  test("a sandbox outlives the commands running in it", async () => {
    const k = kit({ idleTimeout: 60 });
    await k.runTool("sandbox_exec", { command: "true" });
    const own = k.sandboxes[0]!;
    expect(await left(own)).toBeLessThan(61);
    const long = k.runTool("sandbox_exec", { command: "sleep 3" });
    await new Promise((ok) => setTimeout(ok, 1000));
    // The command may run for half an hour, so its sandbox is there that long.
    near(await left(own), 60 + 1800);
    // A short call beside it does not cut that down behind its back.
    await k.runTool("sandbox_exec", { command: "true" });
    await k.runTool("sandbox_read_file", { path: "/etc/hosts" });
    expect(await left(own)).toBeGreaterThan(1800);
    await long;
    near(await left(own), 60);
    // A timeout the model chose is not overruled, during or after.
    const chosen = ((await k.runTool("sandbox_create", { timeout_seconds: 45 })).data as { id: string }).id;
    const second = k.runTool("sandbox_exec", { sandbox_id: chosen, command: "sleep 1" });
    await new Promise((ok) => setTimeout(ok, 500));
    expect(await left(chosen)).toBeLessThan(46);
    await second;
  });

  test("a closed toolkit starts nothing", async () => {
    const k = new Toolkit();
    await k.runTool("sandbox_exec", { command: "true" });
    await k.close();
    for (const call of [
      () => k.runTool("sandbox_exec", { command: "true" }),
      () => k.runTool("sandbox_create", {}),
      () => k.runTool("sandbox_list"),
      () => k.runToolCall({ name: "sandbox_create", input: {}, id: "c1" }),
    ]) {
      const r = await call();
      expect([r.isError, r.code, r.text.includes("closed")]).toEqual([true, "closed", true]);
    }
    expect((await k.runToolCall({ name: "sandbox_create", input: {}, id: "c1" })).callId).toBe("c1");
    expect(await k.runCodeBlocks("```sh\necho hi\n```")).toContain("could not be run");
    expect([await Sandbox.list(), k.sandboxes]).toEqual([[], []]);
    await k.close(); // closing twice is closing

    // With keep, what there is stays, and still nothing more is started.
    const kept = new Toolkit({ keep: true });
    await kept.runTool("sandbox_exec", { command: "true" });
    await kept.close();
    expect((await kept.runTool("sandbox_create", {})).code).toBe("closed");
    expect((await Sandbox.list()).length).toBe(1);
  });

  test("closing while calls are under way leaves nothing", async () => {
    for (const first of ["sandbox_exec", "sandbox_create", "sandbox_fork"]) {
      const k = new Toolkit();
      if (first === "sandbox_fork") await k.runTool("sandbox_exec", { command: "true" });
      const args = first === "sandbox_exec" ? { command: "sleep 0.3" } : {};
      const calls = Array.from({ length: 6 }, () => k.runTool(first, args));
      await new Promise((ok) => setTimeout(ok, 10));
      await k.close();
      const results = await Promise.all(calls);
      expect([first, await Sandbox.list(), k.sandboxes]).toEqual([first, [], []]);
      // Each call either did its work before the close or says it was closed.
      for (const r of results) expect(["", "closed", "sandbox_not_found"]).toContain(r.code);
    }
  });
});
