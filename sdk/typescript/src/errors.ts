/** Base class of every error this SDK throws. */
export class BoxforkError extends Error {
  constructor(message: string) {
    super(message);
    this.name = new.target.name;
  }
}

/** No answer came from the daemon: it is not running, or the address is wrong. */
export class DaemonUnreachable extends BoxforkError {}

/** The daemon answered with an error. */
export class APIError extends BoxforkError {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
}

/** The sandbox, snapshot or file does not exist. A sandbox may have timed out. */
export class NotFound extends APIError {}

/** The API key is missing or wrong. */
export class Unauthorized extends APIError {}

/** The host has no free GPU of the kind asked for. */
export class GPUUnavailable extends APIError {}

/** A container does not see the GPUs it was given, or its GPU driver fails. */
export class GPUCheckFailed extends APIError {}

/**
 * The sandbox was reset to a snapshot while the command or file operation
 * ran, and it was stopped. The sandbox now has the snapshot's files. Run the
 * command again if it is still wanted.
 */
export class SandboxReset extends APIError {}

export function fromResponse(status: number, code: string, message: string): APIError {
  if (status === 401) return new Unauthorized(status, code, message);
  if (status === 404) return new NotFound(status, code, message);
  if (code === "gpu_unavailable") return new GPUUnavailable(status, code, message);
  if (code === "gpu_check_failed") return new GPUCheckFailed(status, code, message);
  if (code === "sandbox_reset") return new SandboxReset(status, code, message);
  return new APIError(status, code, message);
}
