/**
 * boxfork: isolated CPU and GPU sandboxes for AI agents, on your own machines.
 *
 *     import { Sandbox } from "boxfork";
 *
 *     const sbx = await Sandbox.create({ image: "python:3.12" });
 *     await sbx.files.write("/work/hello.py", "print('hello')");
 *     console.log((await sbx.run("python3 /work/hello.py")).stdout);
 *     await sbx.kill();
 */
export { BoxforkError, APIError, DaemonUnreachable, GPUCheckFailed, GPUUnavailable, NotFound, SandboxReset, Unauthorized } from "./errors.js";
export type { ConnectionOptions } from "./http.js";
export { CommandError, Commands, Files, gpus, hostInfo, parseMount, Sandbox, Snapshot, Volume } from "./sandbox.js";
export type {
  CommandResult, CreateOptions, Entry, ForkOptions, GPU, HostInfo, KernelInfo, Mount, RunOptions, SandboxInfo, WriteOptions,
} from "./sandbox.js";
export { Toolkit, ToolResult } from "./toolkit.js";
export type { ToolDefinition, ToolFormat, ToolkitOptions } from "./toolkit.js";
