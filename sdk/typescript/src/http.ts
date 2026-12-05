import { readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

import { AgentboxError, DaemonUnreachable, fromResponse } from "./errors.js";

export const DEFAULT_URL = "http://127.0.0.1:7070";

/** Where a daemon is and the key to it. */
export interface ConnectionOptions {
  /** The daemon's address. Left out: $AGENTBOX_URL, then a daemon on this machine. */
  url?: string;
  /**
   * The API key. Left out: $AGENTBOX_API_KEY, then, for a daemon on this
   * machine only, the key file that daemon wrote.
   */
  apiKey?: string;
}

function dataDir(): string {
  if (process.env.AGENTBOX_DATA_DIR) return process.env.AGENTBOX_DATA_DIR;
  if (process.geteuid?.() === 0) return "/var/lib/agentbox";
  return join(homedir(), ".agentbox");
}

const LOCAL = ["localhost", "127.0.0.1", "[::1]"];
const PROXY_NAMES = ["http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY", "NODE_USE_ENV_PROXY", "NODE_OPTIONS"];

function proxySettings(): Record<string, string | undefined> {
  return Object.fromEntries(PROXY_NAMES.map((name) => [name, process.env[name]]));
}

// What the environment said when this module was loaded. The runtimes that
// send requests through a proxy named in the environment read it when they
// start, so a change made since then is not one they act on.
const atStart = proxySettings();

/**
 * Names the proxy this runtime's fetch would send a request for a daemon on
 * this machine through, or returns "" if it would go there directly.
 *
 * Plain Node ignores proxies named in the environment. Bun follows them, and
 * so does Node when told to, and neither offers a way to go around one for a
 * single request. They leave alone a host that every NO_PROXY and no_proxy
 * that is set lists by name, by name and port, or with "*".
 */
function proxyFor(url: URL, env: Record<string, string | undefined>): string {
  const versions = process.versions as Record<string, string | undefined>;
  const known = Boolean(versions.bun || versions.node) && !("Deno" in globalThis);
  if (known && !versions.bun) {
    const told = env.NODE_USE_ENV_PROXY === "1" || process.execArgv.includes("--use-env-proxy") ||
      (env.NODE_OPTIONS ?? "").includes("--use-env-proxy");
    if (!told) return "";
  }
  const scheme = url.protocol === "https:" ? "https" : "http";
  // Measured on Bun 1.3 and Node 26: only the variable of the address's own
  // scheme counts. A runtime not known here is taken to follow them all.
  const names = [scheme + "_proxy", (scheme + "_proxy").toUpperCase()];
  if (!known) names.push("all_proxy", "ALL_PROXY");
  const set = names.find((name) => env[name]);
  if (!set) return "";
  const host = url.hostname.toLowerCase();
  const port = url.port || (scheme === "https" ? "443" : "80");
  const lists = [env.no_proxy, env.NO_PROXY].filter((list): list is string => Boolean(list));
  const exempt = lists.length > 0 && lists.every((list) =>
    list.split(",").map((entry) => entry.trim().toLowerCase()).some((entry) => entry === "*" || entry === host || entry === `${host}:${port}`));
  return exempt ? "" : set;
}

export type Body = { json: unknown } | { bytes: Uint8Array | ReadableStream<Uint8Array>; length?: number };

export class Connection {
  readonly url: string;
  // Private, so that a connection, or a sandbox or toolkit that holds one,
  // does not show the key when it is logged or serialised.
  readonly #apiKey: string;
  readonly #address: URL;
  readonly #local: boolean;

  /** The API key requests are sent with. */
  get apiKey(): string {
    return this.#apiKey;
  }

  constructor(options: ConnectionOptions = {}) {
    let url = options.url || process.env.AGENTBOX_URL || DEFAULT_URL;
    if (!url.includes("://")) url = "http://" + url;
    let parsed: URL;
    try {
      parsed = new URL(url);
    } catch {
      throw new AgentboxError(`${JSON.stringify(url)} is not a daemon address; it should look like ${DEFAULT_URL}`);
    }
    if ((parsed.protocol !== "http:" && parsed.protocol !== "https:") || !parsed.host) {
      throw new AgentboxError(`${JSON.stringify(url)} is not a daemon address; it should look like ${DEFAULT_URL}`);
    }
    this.url = url.replace(/\/+$/, "");
    let key = options.apiKey || process.env.AGENTBOX_API_KEY || "";
    this.#address = parsed;
    this.#local = LOCAL.includes(parsed.hostname);
    if (!key && this.#local) {
      try {
        key = readFileSync(join(dataDir(), "api-key"), "utf8").trim();
      } catch (e) {
        if ((e as NodeJS.ErrnoException).code !== "ENOENT") throw e;
      }
    }
    if (!key) {
      throw new AgentboxError(
        "no API key: pass apiKey, or set AGENTBOX_API_KEY " +
          "(the daemon keeps its key in the api-key file of its data directory)",
      );
    }
    this.#apiKey = key;
  }

  /** Sends a request and returns the open response. */
  async open(method: string, path: string, query?: Record<string, string>, body?: Body): Promise<Response> {
    let url = this.url + path;
    if (query) url += "?" + new URLSearchParams(query).toString();
    if (this.#local) {
      // A proxy named in the environment is for the world outside. It has no
      // business with the key of a daemon on this machine.
      const proxy = proxyFor(this.#address, atStart) || proxyFor(this.#address, proxySettings());
      if (proxy) {
        throw new AgentboxError(
          `${proxy} is set, and this runtime would send requests for the daemon at ${this.url}, with its API key, ` +
            `through that proxy. Nothing was sent. Start the program with the daemon's host in NO_PROXY, ` +
            `for example NO_PROXY=localhost,127.0.0.1,[::1]`,
        );
      }
    }
    const headers: Record<string, string> = { Authorization: "Bearer " + this.#apiKey };
    // The daemon never redirects. Whatever does is not the daemon, and
    // following it would hand the key to wherever it points.
    const init: RequestInit & { duplex?: "half" } = { method, headers, redirect: "manual" };
    if (body && "json" in body) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body.json);
    } else if (body) {
      headers["Content-Type"] = "application/octet-stream";
      if (body.length !== undefined) headers["Content-Length"] = String(body.length);
      init.body = body.bytes as BodyInit;
      if (!(body.bytes instanceof Uint8Array)) init.duplex = "half"; // a body sent as it is read
    }
    let res: Response;
    try {
      res = await fetch(url, init);
    } catch (e) {
      const cause = (e as { cause?: { code?: string; message?: string } }).cause;
      const reason = cause?.code || cause?.message || (e as Error).message;
      throw new DaemonUnreachable(
        `the agentbox daemon at ${this.url} could not be reached (${reason}); is "agentbox serve" running?`,
      );
    }
    if (res.type === "opaqueredirect" || (res.status >= 300 && res.status < 400)) {
      const to = res.headers.get("Location");
      await res.body?.cancel().catch(() => {});
      throw fromResponse(res.status, "http_error",
        `${this.#address.origin} answered with a redirect${to ? ` to ${JSON.stringify(to)}` : ""}, which the agentbox daemon ` +
          `never does; it was not followed, so that the API key goes nowhere else. Check the address.`);
    }
    if (res.status >= 400) {
      let code = "http_error";
      let message = `the daemon answered ${res.status} ${res.statusText}`.trim();
      try {
        const err = ((await res.json()) as { error?: { code?: string; message?: string } }).error;
        if (err?.code && err.message) [code, message] = [err.code, err.message];
      } catch {
        // not JSON: the status line is all there is to say
      }
      throw fromResponse(res.status, code, message);
    }
    return res;
  }

  /** Sends a request and returns its JSON answer, or undefined if it has none. */
  async call<T = unknown>(method: string, path: string, query?: Record<string, string>, json?: unknown): Promise<T> {
    const res = await this.open(method, path, query, json === undefined ? undefined : { json });
    const text = await res.text();
    return (text.trim() ? JSON.parse(text) : undefined) as T;
  }
}

export function sandboxPath(id: string, rest = ""): string {
  return "/v1/sandboxes/" + encodeURIComponent(id) + rest;
}
