import { expect, test } from "bun:test";

import { GPUCheckFailed } from "../src/index.ts";
import { fromResponse } from "../src/errors.ts";

test("maps a failed GPU check to its own error", () => {
  const error = fromResponse(502, "gpu_check_failed", "GPU check failed: it sees no GPU");
  expect(error).toBeInstanceOf(GPUCheckFailed);
  expect([error.status, error.code]).toEqual([502, "gpu_check_failed"]);
});
