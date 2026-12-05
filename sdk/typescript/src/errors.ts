/** Base class of every error this SDK throws. */
export class AgentboxError extends Error {
  constructor(message: string) {
    super(message);
    this.name = new.target.name;
  }
}

/** No answer came from the daemon: it is not running, or the address is wrong. */
export class DaemonUnreachable extends AgentboxError {}

/** The daemon answered with an error. */
export class APIError extends AgentboxError {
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

export function fromResponse(status: number, code: string, message: string): APIError {
  if (status === 401) return new Unauthorized(status, code, message);
  if (status === 404) return new NotFound(status, code, message);
  if (code === "gpu_unavailable") return new GPUUnavailable(status, code, message);
  return new APIError(status, code, message);
}
