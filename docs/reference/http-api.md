# HTTP API reference

Use this page when you need the exact request, answer, status code or error of a route of the daemon.

It is for a person who writes a client or who reads the code of a client.
The CLI, the Python SDK and the MCP server all use this API, and no other interface to the daemon exists.

A control service, `boxfork-control`, serves the same API for many daemons at one address.
The section [Through a control service](#through-a-control-service) gives the differences.

Source:

- [internal/api/server.go](../../internal/api/server.go) has the routes.
- [internal/sandbox](../../internal/sandbox) has the types and the limits.
- [internal/guest/proto.go](../../internal/guest/proto.go) has the messages of the helper.
- [internal/client/client.go](../../internal/client/client.go) is the Go client that the CLI uses.

## Routes

| Method and path | Function |
|---|---|
| `GET /v1/health` | Tell if the daemon answers. |
| `GET /v1/info` | Describe the daemon. |
| `POST /v1/sandboxes` | Create a sandbox. |
| `GET /v1/sandboxes` | List the sandboxes. |
| `GET /v1/sandboxes/{id}` | Get one sandbox. |
| `DELETE /v1/sandboxes/{id}` | Kill a sandbox. |
| `POST /v1/sandboxes/{id}/pause` | Pause a sandbox. |
| `POST /v1/sandboxes/{id}/resume` | Resume a sandbox. |
| `POST /v1/sandboxes/{id}/timeout` | Set a new timeout. |
| `POST /v1/sandboxes/{id}/exec` | Run a command. |
| `POST /v1/sandboxes/{id}/shell` | Open a terminal in a sandbox. |
| `POST /v1/sandboxes/{id}/ports/{port}` | Open a connection to a port of a sandbox. |
| `GET /v1/sandboxes/{id}/files` | Download a file. |
| `PUT /v1/sandboxes/{id}/files` | Upload a file. |
| `DELETE /v1/sandboxes/{id}/files` | Remove a file or a directory. |
| `GET /v1/sandboxes/{id}/files/stat` | Describe one path. |
| `GET /v1/sandboxes/{id}/files/list` | List a directory. |
| `POST /v1/sandboxes/{id}/files/mkdir` | Make a directory. |
| `POST /v1/sandboxes/{id}/files/rename` | Move a file or a directory. |
| `POST /v1/sandboxes/{id}/snapshot` | Create a snapshot. |
| `POST /v1/sandboxes/{id}/fork` | Fork a sandbox. |
| `POST /v1/sandboxes/{id}/reset` | Put a sandbox back to the files of a snapshot. |
| `GET /v1/snapshots` | List the snapshots. |
| `GET /v1/snapshots/{id}` | Get one snapshot. |
| `DELETE /v1/snapshots/{id}` | Delete a snapshot. |
| `POST /v1/pools` | Create a pool, or change the size of a pool. |
| `GET /v1/pools` | List the pools. |
| `GET /v1/pools/{id}` | Get one pool. |
| `PATCH /v1/pools/{id}` | Change the size of a pool. |
| `DELETE /v1/pools/{id}` | Delete a pool. |
| `POST /v1/volumes` | Create a volume. |
| `GET /v1/volumes` | List the volumes. |
| `DELETE /v1/volumes/{name}` | Delete a volume. |
| `GET /v1/gpus` | List the GPUs of the host. |
| `GET /v1/tools` | List the tools for a model. |
| `POST /v1/tools/{name}` | Do one tool call. |

## General rules

The daemon listens on `127.0.0.1:7070` unless `boxfork serve --listen` gives a different address.
The examples on this page use `http://127.0.0.1:7070` and the environment variable `BOXFORK_API_KEY`.

- A request body is JSON. An empty body is the same as `{}`.
- The maximum size of a JSON body is 8 MiB.
- A field that the API does not know is an error. The daemon does not ignore a field with a wrong name.
- A body that contains more than one JSON value is an error.
- An answer is JSON with the header `Content-Type: application/json`. The file download and the streamed command are the exceptions.
- A time is in RFC 3339 format, in UTC.
- A duration is a JSON number of seconds. A fraction is permitted.
- The daemon changes a positive duration smaller than 1 millisecond to 1 millisecond.
- The daemon changes a duration larger than 100 years to 100 years.
- The daemon does not send a redirect.

The identifiers have these forms:

| Object | Form | Example |
|---|---|---|
| sandbox | `sbx_` and 16 characters | `sbx_k3v7q2mzj5xw4n6a` |
| snapshot | `snap_` and 16 characters | `snap_p4c6w2yzr7mq3b5d` |
| pool | `pool_` and 16 characters | `pool_h5n2x7tva3kq6m4c` |
| volume | The name that the client gives | `data` |

The 16 characters are lower-case letters and the digits 2 to 7.

## Authentication

Each route except `GET /v1/health` needs the API key. Send the key in one of these two headers:

```
Authorization: Bearer <key>
X-API-Key: <key>
```

If a request has an `Authorization` header with the `Bearer` scheme, the daemon uses that header and ignores `X-API-Key`.
The daemon reads the word `Bearer` in upper case or in lower case.

A request without the correct key gets status 401 and the error code `unauthorized`.
The answer has the header `WWW-Authenticate: Bearer realm="boxfork"`.

```sh
curl -i http://127.0.0.1:7070/v1/info
```

```
HTTP/1.1 401 Unauthorized
Content-Type: application/json
Www-Authenticate: Bearer realm="boxfork"

{"error":{"code":"unauthorized","message":"send the API key as \"Authorization: Bearer <key>\""}}
```

The daemon has one API key. A client that has the key can see and change all sandboxes.
[configuration.md](configuration.md) tells you where the daemon keeps the key.

## Errors

An error answer has a status code of 400 or more and this body:

```json
{"error": {"code": "sandbox_not_found", "message": "no sandbox with that id; it may have timed out or been killed"}}
```

`code` is a stable name for a program. `message` is text for a person.

The column "Safe to send again" says if the same request can go again with no second effect. "Yes" means that the daemon did no part of the work, or removed what it started.
It does not say that the second request succeeds: first do what the last column says.
An empty cell means that the code does not make the answer certain. Then read the state first, for example with `GET /v1/sandboxes/{id}`.

| Code | Status | Meaning | Safe to send again | What to do |
|---|---|---|---|---|
| `unauthorized` | 401 | The API key is missing or wrong. | Yes. The daemon checks the key before the route runs. | Send the key of the daemon in `Authorization: Bearer`. See [The API answers 401](../troubleshooting.md#the-api-answers-401). |
| `invalid_request` | 400 | The request is wrong. The message tells you which field. | Yes. The daemon checks the fields before it does the work, or it removes the container that it started. | Correct the field that the message names. |
| `not_found` | 404 | The method and the path are not a route. Also: a file or a directory does not exist in the sandbox. | | Correct the path of the route, or the path in the sandbox. |
| `sandbox_not_found` | 404 | No sandbox has that identifier. Possibly its timeout ended, or a client killed it. | | Create a new sandbox. A snapshot that you made before keeps the files. |
| `snapshot_not_found` | 404 | No snapshot has that identifier. | Yes. The daemon looks for the snapshot before it starts a container, or it removes the container. | Use an identifier from `GET /v1/snapshots`. |
| `pool_not_found` | 404 | No pool has that identifier. | Yes. The daemon looks for the pool before it changes it. | Use an identifier from `GET /v1/pools`. |
| `volume_not_found` | 404 | No volume has that name. | | Create the volume first, or use a name from `GET /v1/volumes`. |
| `unknown_tool` | 404 | No tool has that name. | Yes. The daemon looks for the tool before it calls it. | Use a name from `GET /v1/tools`. |
| `sandbox_paused` | 409 | The sandbox is paused. Resume it first. | Yes. The daemon refuses before it starts the work. | Send `POST /v1/sandboxes/{id}/resume`, then send the request again. |
| `sandbox_reset` | 409 | A reset of the sandbox stopped the command or the file operation. The sandbox now has the files of the snapshot. Send the request again if necessary. | | Send the request again only if the work can run two times. |
| `sandbox_stuck` | 409 | The sandbox is suspended and the daemon cannot wake it. The message tells you what to change. | Yes. The sandbox stays suspended, with its files. | Do what the message says, for example make the volume again. Or kill the sandbox. |
| `helper_too_old` | 409 | The sandbox carries a helper of a build before the operation. Make the sandbox again. | Yes. The helper did not know the command. | Make the sandbox again, for example from a snapshot of it. |
| `port_closed` | 502 | Nothing in the sandbox listens on the port of the request. | Yes. No connection to the port opened. | Start the program that listens on the port, and wait until it listens. |
| `already_exists` | 409 | A volume with that name exists. | Yes. The daemon made no volume. | Use the volume that exists, or a different name. |
| `in_use` | 409 | A sandbox or a pool uses the snapshot or the volume. | Yes. The daemon deleted nothing. | Delete the pool or kill the sandboxes that the message names, then send the request again. |
| `gpu_unavailable` | 409 | The host cannot give the GPUs that the request asks for. The message tells you why. | Yes. The daemon gives the GPUs before it starts the container. | Wait for a free GPU, or ask for fewer GPUs. `GET /v1/gpus` shows who holds each GPU. |
| `gpu_check_failed` | 502 | The container does not see the GPUs it was given, or its GPU driver fails. | Yes. A create or fork leaves no sandbox; a reset keeps the sandbox as it was; a failed wake leaves it suspended with its files. | Check the GPU setup of the container engine, for example `--gpu-driver`, then try again. |
| `limit_reached` | 429 | The host is at a limit: sandboxes, snapshots, volumes or waiting sandboxes. | Yes. The daemon checks the limit before it does the work, and a fork removes its copies. | Remove what you do not need, or ask the operator to raise the limit. |
| `daemon_stopping` | 503 | The daemon is stopping, so it opens no terminal session and no port bridge. The sandboxes continue to run. | Yes. The daemon answers before the upgrade of the connection, and opened nothing. | Send the request again when the daemon runs. |
| `unsupported` | 501 | This host cannot do the operation. For example, snapshots do not work on the host. | | Do not send it again to this host. The message gives the reason. |
| `too_large` | 413 | The request body is larger than the limit. | Yes. The helper discards a file upload that is cut. | Send a smaller body: a JSON body has a maximum of 8 MiB, and a file upload of 4 GiB. |
| `too_large` | 422 | The answer of the helper is larger than 32 MiB. This occurs for a directory with very many entries. | | List a smaller directory. |
| `permission_denied` | 403 | A file operation got a permission error in the sandbox. | | Use a path that the user of the sandbox can write. |
| `is_directory` | 400 | The path of a file operation is a directory. | | Give the path of a file. |
| `not_directory` | 400 | A part of the path of a file operation is not a directory. | | Correct the path. |
| `invalid_argument` | 400 | The helper refused a file operation. For example, the path is not a regular file. | | Read the message, and correct the path. |
| `io_error` | 500 | A file operation failed in the sandbox for a different reason. | | Read the message. Then read the file again, to see its state. |
| `internal` | 500 | The daemon or the engine failed. The message has the cause. | | Read the log of the daemon, which has the error. |
| `no_cluster` | 409 | Only from a control service: no cluster has the labels of `placement`, or no cluster can hold the snapshot and the volumes of the request. | Yes. The control service sent the request to no cluster. | Change the `placement`, or join a cluster with those labels. |
| `cluster_unavailable` | 503 | Only from a control service: the cluster of the request has no open connection to the control service. Send the request again later. | Yes. The control service sent the request to no cluster. | Send the request again when the cluster is back. |
| `cluster_unavailable` | 502 | Only from a control service: the connection to the cluster broke during the request. | | Read the state of the object before you send the request again. |
| `cluster_conflict` | 409 | Only from a control service: two or more clusters say that they have the object, and the control service does not know which cluster has it. The request goes to no cluster. | Yes. The request went to no cluster. | Tell the operator of the control service. `boxfork-control forget` removes a cluster. |

Notes:

- A request for a method and a path that are not a route gets status 404. The daemon does not send status 405.
- The daemon answers 404 for an unknown path also when the request has no API key.
- If the client closes the connection before the answer, the daemon sends nothing.
- When the answer is `internal`, the daemon writes the error to its log.

## Info

### `GET /v1/health`

This route tells you that the daemon answers. It does not need the API key.

```sh
curl http://127.0.0.1:7070/v1/health
```

```json
{"status":"ok"}
```

### `GET /v1/info`

This route describes the daemon. Status: 200.

| Field | Type | Meaning |
|---|---|---|
| `version` | string | The version of the daemon. A build without a version gives `dev`. |
| `isolation` | string | `gvisor`, `container` or `process`. With `container`, sandboxes share the kernel of the host. With `process`, there is no container at all. See [The process isolation mode](#the-process-isolation-mode). |
| `kernel` | object | What the kernel of the machine enforces for the sandboxes. The field is there only with the isolation `process`. A daemon of a build before this field does not give it. See the table below. |
| `network_isolated` | boolean | `true` if the engine blocks traffic between sandboxes that have networking. |
| `metadata_blocked` | boolean | `true` if the firewall of the machine keeps sandboxes from the metadata service of the cloud. The daemon reads this value again for each request. |
| `snapshots` | boolean | `true` if snapshot and fork work on this host. The daemon does a test at start. |
| `engine` | string | The type of the engine: `docker` or `podman`. |
| `engine_version` | string | The version of the engine. |
| `gpus` | integer | The number of GPUs on the host. |
| `sandboxes` | integer | The number of sandboxes that the list shows. |
| `name_servers` | array of strings | The name servers that a new sandbox gets where the engine names none that the sandbox can reach. The field is absent where each sandbox keeps the name servers of the engine. |
| `name_servers_from` | string | Where those name servers come from: `--dns`, the path of a resolver file of the machine, `the container engine`, `the container the daemon runs in`, or `none`. The isolation `process` gives `the container the daemon runs in`. A daemon of a build before this field does not give it. |

The object `kernel` has these fields:

| Field | Type | Meaning |
|---|---|---|
| `release` | string | The release of the kernel, for example `7.1.8`. |
| `landlock_abi` | integer | How much Landlock the kernel has: files from 1, a move of a file between directories from 2, a shorter file from 3, TCP ports from 4, an ioctl on a device from 5. |
| `ports` | boolean | `true` if the kernel holds each sandbox to its own range of TCP ports. The daemon measures this at its start, under the Landlock rules and the seccomp filter of a sandbox, and does not read it off the ABI. Where it is `false`, a sandbox can listen on a port of the range of another sandbox, only the port bridge stays in the range, and the daemon refuses a sandbox with `network: false`. |
| `ports_why` | string | What stood in the way of that measurement, for example a Landlock ABI below 4. The field is absent where nothing did. |
| `ports_from`, `ports_to` | integer | The window that the range of ports of each sandbox comes from, both ends included. It ends below the ports that the kernel picks for itself, so no such port is in the range of a sandbox. |

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" http://127.0.0.1:7070/v1/info
```

```json
{
  "version": "0.1.0",
  "isolation": "gvisor",
  "network_isolated": true,
  "metadata_blocked": true,
  "snapshots": true,
  "engine": "docker",
  "engine_version": "29.1.0",
  "gpus": 0,
  "sandboxes": 2,
  "name_servers": ["168.63.129.16"],
  "name_servers_from": "/run/systemd/resolve/resolv.conf"
}
```

With the isolation `process`, the answer has the object `kernel`, and `engine_version` is the release of the kernel:

```json
{
  "version": "0.4.1",
  "isolation": "process",
  "network_isolated": false,
  "metadata_blocked": false,
  "snapshots": true,
  "engine": "process",
  "engine_version": "7.1.8",
  "gpus": 0,
  "sandboxes": 2,
  "kernel": {"release": "7.1.8", "landlock_abi": 9, "ports": true, "ports_from": 10000, "ports_to": 32767},
  "name_servers_from": "the container the daemon runs in"
}
```

On a kernel with a Landlock ABI below 4, the object is `{"release": "...", "landlock_abi": 3, "ports": false, "ports_why": "this kernel's Landlock ABI is 3, and Landlock governs TCP ports from ABI 4", "ports_from": 10000, "ports_to": 32767}`.

## Sandboxes

### The sandbox object

Many routes answer with a sandbox object.

| Field | Type | Meaning |
|---|---|---|
| `id` | string | The identifier of the sandbox. |
| `image` | string | The image of the sandbox. For a sandbox from a snapshot, this is the image of the original sandbox. |
| `state` | string | `running`, `paused` or `suspended`. |
| `isolation` | string | `gvisor`, `container` or `process`. |
| `cpus` | number | The CPU limit, in cores. 0 means no limit, which is the value of each sandbox of the isolation `process`. |
| `memory_mb` | integer | The memory limit, in MiB. 0 means no limit, which is the value of each sandbox of the isolation `process`. |
| `gpus` | array | The GPUs of the sandbox. Each item has `index`, `uuid`, `name` and `memory_mb`. Absent when the sandbox has no GPU. |
| `network` | boolean | `true` if the sandbox has networking. |
| `metadata` | object | The metadata that the client gave. Absent when empty. |
| `created_at` | time | The time of creation. For a sandbox from a pool, the time when the daemon handed it out. |
| `gpu_verified` | boolean | `true` if the sandbox reported exactly its own GPUs. Absent when `false`. |
| `suspend_after_seconds` | integer | The idle time before the daemon suspends the sandbox. Absent when the daemon never suspends it. |
| `unsaved_paths` | array of strings | The directories that the image keeps in its own volumes. A snapshot does not contain them. The daemon does not suspend a sandbox that has such a directory. Absent when empty. |
| `volumes` | array | The mounted volumes: those of the request and the default volumes of the daemon. Each item has `name`, `path` and, if read-only, `read_only`. Absent when empty. |
| `snapshot` | string | The snapshot from which the daemon created the sandbox. Absent for a sandbox from an image. |
| `expires_at` | time | The time when the daemon kills the sandbox. Absent for a sandbox without a timeout and for a paused sandbox. |
| `workdir` | string | The directory where a command starts when it names none: the working directory of the image. With the isolation `process`, it is the folder of the sandbox, which changes at a reset and at a wake. Absent from a daemon of an earlier build. |

### `POST /v1/sandboxes`

This route creates a sandbox and starts it. All fields are optional.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `image` | string | The default image of the daemon (`ubuntu:24.04` unless `--default-image` gives a different one) | The image to start from. The first character is a letter or a digit. The other permitted characters are letters, digits and `._:/@-`. The text `..` is not permitted. |
| `snapshot` | string | none | The identifier of a snapshot to start from. Do not give `image` and `snapshot` together. |
| `cpus` | number | 2 | CPU cores. 0 gives the default. A negative number is an error. |
| `memory_mb` | integer | 1024, or 8192 for a sandbox with a GPU | Memory in MiB. 0 gives the default. A negative number is an error. |
| `gpu` | integer, boolean or object | no GPU | The GPUs to attach. See the table below. |
| `timeout_seconds` | number | The default timeout of the daemon (300 unless `--default-timeout` gives a different one) | The life of the sandbox. 0 means that the sandbox never ends. A negative number is an error. |
| `env` | object of strings | none | Environment variables for the sandbox. A name must not be empty and must not contain `=`. The name `NVIDIA_VISIBLE_DEVICES` is not permitted. |
| `metadata` | object of strings | none | Labels for the client. The daemon stores them and returns them. |
| `network` | boolean | `true` | `false` gives a sandbox without networking. |
| `suspend_after_seconds` | number | The `--gpu-idle-suspend` value for a sandbox with a GPU; never for other sandboxes | The idle time before the daemon suspends the sandbox. 0 means never. A value other than 0 must be 10 or more. The daemon rounds the value up to a full second. |
| `volumes` | array of objects | none | The volumes to mount. See the table below. |
| `placement` | object of strings | none | For a control service: the labels that the cluster of the sandbox must have. A daemon accepts the field and ignores it. See [Through a control service](#through-a-control-service). |

The `gpu` field has these forms:

| Value | Meaning |
|---|---|
| `0`, `false` or `null` | No GPU. |
| `true` | One GPU. |
| a positive integer | That number of full GPUs. |
| an object | `count` (integer, default 1), `model` (string) and `min_memory_mb` (integer). `model` must be a part of the name of the device; upper case and lower case are equal. `min_memory_mb` is the minimum memory of each device. A `count` of 0 means no GPU. |

Each item of `volumes` has these fields:

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `name` | string | necessary | The name of a volume that exists. |
| `path` | string | necessary | The absolute path in the sandbox. No `..`, no slash at the end, no `:` and no `,`. Not `/`. Not at or below `/.boxfork`, `/proc`, `/sys` or `/dev`. |
| `read_only` | boolean | `false` | `true` mounts the volume read-only. |

More limits and rules:

- A sandbox mounts a maximum of 16 volumes. The default volumes of the daemon are in that number.
- Two volumes cannot have the same path.
- A volume in the request at the path of a default volume replaces the default volume in this sandbox.
- If `--max-timeout` is set, a `timeout_seconds` of 0 or a larger value than the maximum is an error.
- An image that holds the files of a snapshot (`boxfork-snapshot:...`) is not permitted in `image`. Use `snapshot`.
- The daemon refuses `suspend_after_seconds` larger than 0 if the image keeps a directory in its own volume.
- The daemon does not write `env` to the state file.

Status codes:

| Status | Code | Cause |
|---|---|---|
| 201 | | The sandbox runs. The body is the sandbox object. |
| 400 | `invalid_request` | A field is wrong, or the engine did not find the image. |
| 404 | `snapshot_not_found` | The snapshot does not exist. |
| 404 | `volume_not_found` | A volume in `volumes` does not exist. |
| 409 | `gpu_unavailable` | The host has no GPU, or not sufficient free GPUs. |
| 502 | `gpu_check_failed` | The new sandbox's container failed its GPU check, so no sandbox was made. |
| 429 | `limit_reached` | The host is at its `--max-sandboxes` limit. |
| 501 | `unsupported` | The request has `suspend_after_seconds` larger than 0, and the host cannot save the files of a sandbox. |

```sh
curl -X POST http://127.0.0.1:7070/v1/sandboxes \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"image": "python:3.12", "timeout_seconds": 600, "metadata": {"job": "tests"}}'
```

```json
{
  "id": "sbx_k3v7q2mzj5xw4n6a",
  "image": "python:3.12",
  "state": "running",
  "isolation": "gvisor",
  "cpus": 2,
  "memory_mb": 1024,
  "network": true,
  "metadata": {"job": "tests"},
  "created_at": "2026-12-05T10:15:30.412683Z",
  "expires_at": "2026-12-05T10:25:30.412683Z"
}
```

Notes:

- If a pool has a waiting sandbox for the same request, the daemon hands out that sandbox. See [Pools](#pools).
- If the client closes the connection before the answer, the daemon kills the new sandbox.
- The daemon pulls the image if the engine does not have it. The first sandbox of an image can take a long time.
- Before the daemon answers, it makes sure that the helper in the sandbox answers.

### `GET /v1/sandboxes`

This route lists the sandboxes, the oldest first. Status: 200.
The list does not show a waiting sandbox of a pool. It does not show a fork that is not complete.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" http://127.0.0.1:7070/v1/sandboxes
```

```json
{
  "sandboxes": [
    {
      "id": "sbx_k3v7q2mzj5xw4n6a",
      "image": "python:3.12",
      "state": "running",
      "isolation": "gvisor",
      "cpus": 2,
      "memory_mb": 1024,
      "network": true,
      "created_at": "2026-12-05T10:15:30.412683Z",
      "expires_at": "2026-12-05T10:25:30.412683Z"
    }
  ]
}
```

### `GET /v1/sandboxes/{id}`

This route returns one sandbox object. Status: 200, or 404 with `sandbox_not_found`.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a
```

The answer is a sandbox object, as in the example of `POST /v1/sandboxes`.

### `DELETE /v1/sandboxes/{id}`

This route kills a sandbox. The daemon removes the container and all files in it.
The daemon releases the GPUs of the sandbox after the engine removed the container.

Status: 204 without a body, or 404 with `sandbox_not_found`.

```sh
curl -i -X DELETE -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a
```

```
HTTP/1.1 204 No Content
```

If the client closes the connection, the daemon continues the kill for a maximum of 1 minute.
A volume that the sandbox mounted stays.

### `POST /v1/sandboxes/{id}/pause`

This route pauses a sandbox. The request has no body. Status: 200 with the sandbox object.

- The timeout clock stops. The answer has no `expires_at`.
- If the sandbox is paused, the daemon changes nothing and returns the sandbox.
- If the sandbox is suspended, the daemon wakes it first.
- A paused sandbox refuses commands and file operations with `sandbox_paused`.

```sh
curl -X POST -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/pause
```

```json
{
  "id": "sbx_k3v7q2mzj5xw4n6a",
  "image": "python:3.12",
  "state": "paused",
  "isolation": "gvisor",
  "cpus": 2,
  "memory_mb": 1024,
  "network": true,
  "created_at": "2026-12-05T10:15:30.412683Z"
}
```

### `POST /v1/sandboxes/{id}/resume`

This route resumes a paused sandbox. The request has no body. Status: 200 with the sandbox object.

- The timeout clock starts again with the time that was left. The minimum is 1 second.
- If the sandbox is not paused, the daemon changes nothing and returns the sandbox.
- If the sandbox is suspended, the daemon wakes it. Use this route to wake a sandbox before you need it.

```sh
curl -X POST -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/resume
```

The answer is the sandbox object with `"state": "running"` and a new `expires_at`.

### `POST /v1/sandboxes/{id}/timeout`

This route starts the timeout clock again from the present time.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `timeout_seconds` | number | necessary | The sandbox ends this number of seconds from now. 0 means that the sandbox never ends. The limits are the same as for `POST /v1/sandboxes`. |

Status: 200 with the sandbox object. 400 with `invalid_request` if the field is absent or out of the limits. 404 with `sandbox_not_found`.

For a paused sandbox, the daemon stores the value as the time that is left. The clock starts when the client resumes the sandbox.

```sh
curl -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/timeout \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"timeout_seconds": 1800}'
```

```json
{
  "id": "sbx_k3v7q2mzj5xw4n6a",
  "image": "python:3.12",
  "state": "running",
  "isolation": "gvisor",
  "cpus": 2,
  "memory_mb": 1024,
  "network": true,
  "created_at": "2026-12-05T10:15:30.412683Z",
  "expires_at": "2026-12-05T10:47:02.118204Z"
}
```

## Commands

### `POST /v1/sandboxes/{id}/exec`

This route runs one command in a sandbox.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `cmd` | string | none | A command line for a shell. The helper runs it with `/bin/bash -c` if the image has `/bin/bash`, and with `/bin/sh -c` if not. |
| `argv` | array of strings | none | A program and its arguments. The helper runs them directly, without a shell. |
| `cwd` | string | The directory in which the engine starts the helper | The directory of the command. |
| `env` | object of strings | none | Environment variables for this command. They replace variables of the sandbox that have the same name. |
| `timeout_seconds` | number | 0 | The helper kills the command after this time. 0 means no time limit. A negative number is an error. |
| `stdin` | string | none | Text that the daemon sends to the standard input of the command. Then the daemon closes the standard input. |
| `stdin_base64` | string | none | The same as `stdin`, for input that is not text, in base64. |
| `stream` | boolean | `false` | `true` makes the daemon stream the output. |

Rules:

- Give exactly one of `cmd` and `argv`.
- Give `stdin` or `stdin_base64`, not the two together.
- Without `stdin` and `stdin_base64`, the command reads from `/dev/null`.
- Each command is a new process. A `cd` in one command has no effect on the next command.
- If the sandbox is suspended, the daemon wakes it first.

Status codes:

| Status | Code | Cause |
|---|---|---|
| 200 | | The daemon ran the command, or started the stream. A command that fails also gives 200. |
| 400 | `invalid_request` | A field is wrong. |
| 404 | `sandbox_not_found` | The sandbox does not exist, or it ended while the command ran. |
| 409 | `sandbox_paused` | The sandbox is paused. |
| 409 | `sandbox_reset` | A reset of the sandbox stopped the command. |
| 409 | `sandbox_stuck` | The sandbox is suspended and cannot wake. |
| 409 | `gpu_unavailable` | The sandbox is suspended and no GPU is free for it. |
| 502 | `gpu_check_failed` | The new container failed its GPU check. The sandbox stays suspended, with its files. |

#### The answer without a stream

The daemon waits until the command ends. Then it answers with these fields:

| Field | Type | Meaning |
|---|---|---|
| `stdout` | string | The standard output. |
| `stderr` | string | The standard error output. |
| `exit_code` | integer | The exit code of the command. For a command that a signal ended, 128 plus the number of the signal. 127 if the helper cannot start the command. |
| `signal` | string | The signal that ended the command, for example `SIGKILL`. Absent when no signal ended it. |
| `timed_out` | boolean | `true` if the time limit ended the command. Absent when `false`. |
| `error` | string | The reason why the helper cannot start the command. Absent when the command started. |
| `truncated` | boolean | `true` if an output was longer than the limit. Absent when `false`. |

The daemon keeps the first 4 MiB of `stdout` and the first 4 MiB of `stderr`. It drops the remainder and sets `truncated`.
The daemon replaces bytes that are not valid UTF-8 with the replacement character.

```sh
curl -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/exec \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"cmd": "python3 -c \"print(6 * 7)\"", "timeout_seconds": 30}'
```

```json
{"stdout":"42\n","stderr":"","exit_code":0}
```

A command that the time limit ended gives this answer:

```json
{"stdout":"","stderr":"","exit_code":137,"signal":"SIGKILL","timed_out":true}
```

The daemon sends a command of this type through the kept connection of the sandbox when that is possible.
A command with more than 1 MiB of input gets its own connection.
If the client closes the connection, the daemon stops the command and all processes that the command started.

#### The streamed answer

With `"stream": true`, the answer has the header `Content-Type: application/x-ndjson`.
Each line is one JSON object, an event. The daemon sends each event immediately.
The answer also has the headers `Cache-Control: no-store` and `X-Accel-Buffering: no`.

| `type` | Other fields | Meaning |
|---|---|---|
| `started` | `pid` (integer) | The process exists. |
| `stdout` | `data` (string, base64) | A part of the standard output. |
| `stderr` | `data` (string, base64) | A part of the standard error output. |
| `exit` | `exit_code` (integer), `signal`, `timed_out`, `error` | The command ended. This is the last event. The fields have the same meaning as in the answer without a stream. |
| `error` | `message` (string), `code` (string) | The command did not end in the usual way. This is the last event. `code` is `sandbox_reset` when a reset stopped the command. In other cases `code` is absent: the daemon lost the connection to the sandbox. |

Rules for the stream:

- `data` is base64 because the output is not always text. A part can end in the middle of a character.
- The stream has no limit on the size of the output.
- An error before the first event is an ordinary error answer with its status code.
- An error after the first event is an `error` event, because the daemon sent status 200 before.
- If the stream ends without an `exit` event or an `error` event, the client does not know if the command ended.
- If the client closes the connection, the daemon stops the command.
- A streamed command does not use the kept connection.

```sh
curl -N -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/exec \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"argv": ["sh", "-c", "echo one; echo two >&2"], "stream": true}'
```

```
{"type":"started","pid":27}
{"type":"stdout","data":"b25lCg=="}
{"type":"stderr","data":"dHdvCg=="}
{"type":"exit","exit_code":0}
```

## Terminals

### `POST /v1/sandboxes/{id}/shell`

Open a terminal in a sandbox and start a program on it.
Use this route for a program that a person types to, such as a shell or an editor.
Use [`POST /v1/sandboxes/{id}/exec`](#post-v1sandboxesidexec) for a command that runs and ends.

A terminal is two streams that last, not a request and an answer.
Thus this route is the one route that does not answer with a body.
On success the daemon answers `101 Switching Protocols`, and the connection becomes a stream of frames in both directions.

Send these headers with the request:

| Header | Value |
|---|---|
| `Connection` | `Upgrade` |
| `Upgrade` | `boxfork-shell` |

The daemon reads the two headers as the HTTP rules have them: the case does not matter, and `Connection` can carry more tokens.
A request without them gets 400 with the code `upgrade_required`, and the daemon starts no program.

The request body is JSON:

| Field | Type | Default | Meaning |
|---|---|---|---|
| `argv` | array of strings | The shell of the sandbox | The program and its arguments. The daemon runs it directly, with no shell in front of it. |
| `env` | object | None | Environment variables, on top of those of the sandbox. |
| `cwd` | string | The directory of the image | The directory to start in. |
| `tty` | boolean | `true` | Give the program a terminal. With `false` the session has none. |
| `cols` | integer | 80 | The columns of the terminal, from 1 to 65535. A session with `tty` false refuses it. |
| `rows` | integer | 24 | The rows of the terminal, from 1 to 65535. A session with `tty` false refuses it. |

#### The two kinds of session

A session runs with a terminal in the sandbox or without one, as `ssh` does with and without `-t`.
An old daemon does not know the field `tty` and refuses a request that has it.

| | With a terminal | Without a terminal |
|---|---|---|
| The two outputs of the program | The terminal joins them into data frames | Apart: data frames and error frames |
| The end of the input | An end-of-input frame, which the daemon turns into the end-of-file character | An end-of-input frame |
| The size | `cols` and `rows`, and resize frames | None; the daemon refuses both |
| A key such as `Ctrl-C` | The terminal in the sandbox makes the signal | A byte of the input, and nothing more |

A client whose own input is a terminal asks for a terminal.
A client whose own input is a pipe or a file asks for a session without one.
The end of its input is then the end of the input of the program.

Without `argv` the daemon starts the shell of the sandbox: `/bin/bash` where the image has it, else `/bin/sh`.
The sandbox answers that question itself, so the daemon needs no second call to find out.
The daemon also sets `TERM` to `xterm-256color`, unless `env` gives a value for `TERM`.

The daemon starts the program on a terminal of the engine.
The program thus sees its input as a terminal, and the keys that end or stop a program work.
The program does not go through the helper.

#### The frames

One frame is three parts, one after the other:

1. One byte: the type.
2. Four bytes: the length of the payload, with the biggest byte first.
3. The payload, of that length.

| Type | Name | Direction | Payload |
|---|---|---|---|
| 0 | Data | Both | From the client, what the person typed. From the daemon, what the program wrote to its output. |
| 1 | Resize | To the daemon | Four bytes: the columns and then the rows, each as two bytes with the biggest byte first. |
| 2 | Exit | From the daemon | Four bytes: the exit code of the program, with the biggest byte first. This is the last frame. |
| 3 | Error output | From the daemon | What the program wrote to its error output. Only in a session without a terminal. |
| 4 | End of input | To the daemon | Empty. It says that nothing more comes. In both kinds of session. |

Rules for the frames:

- A payload has a maximum of 1 MiB. The daemon closes the connection on a larger frame.
- The daemon closes the connection on a frame of a type that it does not know.
- A client must ignore a frame of a type that it does not know. A later version can add one.
- In a session with a terminal, the terminal joins the two outputs of the program.
  A data frame then holds no mark of standard output or standard error, and the daemon sends no error frame.
- In a session without a terminal the two outputs are apart: the output in data frames and the error output in error frames.
  The order between the two is the order in which the program wrote them, as far as the engine keeps it.
- A data frame and an end-of-input frame reach the program in the order in which the client sent them.
  Thus a program reads every byte of its input before the end of it.
- The input of the program is a stream and the daemon drops nothing of it.
  While the program does not read its input, and its input buffer is full, the daemon stops reading the connection.
  The connection fills up and the client waits, as it does with `ssh`.
  Two things wait with it: a resize frame that comes after unread input, and the notice that the client went away.
  The daemon sees that a client went away when the program next reads, writes or ends, or at the timeout of the sandbox.
- An end-of-input frame in a session with a terminal becomes one end-of-file character in the input of the program.
  A terminal has no second stream to close, and the end of an input is a character there.
  The daemon sends that character once.
  A program on a terminal does not have to take it as the end of its input, as with `ssh -tt`.
  Thus the input of such a session must end the program itself, for example with `exit`.
- A resize frame in a session without a terminal changes nothing. Such a program has no size.
- The data is not base64. A frame carries the bytes as they are.

#### The end of a session

The program ends, and then the daemon does these things, in this order:

1. It sends the last of what the program wrote, in data frames and error frames.
2. It asks the engine for the exit code, for a maximum of five seconds, and sends the exit frame.
3. It closes its half of the connection, so the client reads the end of the stream after that frame.
4. It reads away what the client still sends, until the client closes too or ten seconds pass.

The daemon puts no deadline on what it writes to the client.
A client that reads slowly, such as `boxfork shell sbx | less`, gets all the output and the exit frame.
TCP keep-alive on the connection is what finds a client that is really gone.
Go puts keep-alive on each connection that it accepts, with 15 seconds of idle time, and the connection of a session keeps it.

How long a client that is gone holds a session is thus the time of the host.
These are the numbers with the defaults of Linux:

| The connection | How long |
|---|---|
| Nothing left to send | 150 seconds: 15 seconds of idle time, then 9 probes 15 seconds apart |
| Output that the client did not acknowledge | About 15 minutes: Linux sends no probe then, and `net.ipv4.tcp_retries2` of 15 gives 924.6 seconds for the retransmission timer |
| Input that the program does not read, and a program that writes nothing | The timeout of the sandbox |

A session is use of its sandbox for as long as it is open.
Give each sandbox a timeout, which is the one bound that always holds.

Step 3 and step 4 are in that order for a reason.
A connection that is closed while input on it is unread is a reset of the connection on the other side.
A reset drops what the client did not read yet, which is the end of the output and the exit frame.

A session can also end with no exit frame. The client then does not know how the program ended.
This happens in four cases:

- The sandbox goes while the session is open: a kill, a reset, or the timeout of the sandbox.
  The program went with the container of the sandbox.
- The daemon stops. The daemon ends the program with the hangup.
- The engine gives no exit status in five seconds.
  A program that closes its outputs keeps its terminal, so it can still run.
  The daemon sends the hangup for that session.
- The stream of the program from the engine stops in the middle of a part.
  The daemon does not know how the program ended, and it sends the hangup for that session.
  An engine that closes its connection when the program ends is not this case.
  The daemon then asks for the exit status and sends the exit frame.

In each case the daemon asks the engine for no exit status, or it does not take one.
A status that the engine answers with is the status of the kill or of the hangup, and not the status that the program chose.

If the client closes the connection, the daemon ends the program in the sandbox.
A client that closes only the half it writes on is also a client that left.
The daemon ends the program of such a session and sends no exit frame: use an end-of-input frame to say that nothing more comes.

The daemon sends the hangup itself, and it does not wait for the engine.
The engine keeps the terminal of the exec open after the daemon closes its connection to it.
Thus nothing in the sandbox sees that the terminal is gone.
The daemon gives the program of each session the variable `BOXFORK_SESSION`, with a name for that session.
When a client goes away, the daemon runs one command in the sandbox that sends `SIGHUP` to each process that carries that name.
A process that the session started carries it too, because it is in the environment.

The helper does this work with the command `guest hangup <NAME>=<value>`, which walks `/proc` and reads the environment of each process.
It needs no program of the image. A sandbox with a helper of an earlier build gets a line of shell instead, which needs `tr` and `grep`.

This is best effort about the program. A program that ignores `SIGHUP` stays, and the timeout of the sandbox is what ends it then.
It is not best effort about the sending. A hangup that the daemon cannot send is never reported as done.
A paused sandbox takes no command, so its hangup waits for the resume of the sandbox.

The mark is the environment and not a terminal, so the hangup reaches more than a real hangup does.
A process that a session started under `setsid`, or in a pane of `tmux`, carries the mark and gets the signal.
A real terminal that closes does not reach such a process.

A client cannot set `BOXFORK_SESSION` itself: the daemon answers `invalid_request`.

The daemon also sends the hangup on these ways out, so that no session leaves a program behind:

| Way out | What the daemon does |
|---|---|
| The client closes the connection, or it breaks | One hangup for that session |
| The connection cannot be handed over, or the upgrade cannot be sent on it | One hangup for that session |
| The engine started the program and could not hand back its stream | One hangup for that session |
| The daemon stops | One hangup for each session that is open |
| The engine gives no exit status for the program | One hangup for that session |

**The limit:** the daemon hangs up only the sessions that it knows.
A daemon that was killed, and not stopped, knows nothing of the sessions that were open.
The program of such a session runs on until the timeout of the sandbox ends it, or until somebody ends it.
A start of the daemon sends no hangup at all.

A job that a session left in the background carries the mark of that session for as long as it runs.
The daemon never signals such a job: a session that ends cleanly sends no hangup, and the start of the daemon sends none either.
Thus `boxfork shell sbx`, then `python train.py > log &`, then `exit` leaves the job running, and a restart of the daemon for an upgrade keeps it.

#### Rules of the sandbox

A session follows the rules of a command:

- A suspended sandbox wakes for a session.
- A session is use of the sandbox while it is open. The daemon does not suspend a sandbox that has an open session.
  The idle time of the sandbox starts again when the session ends.
- The timeout of the sandbox still ends the session.
- A kill or a reset of the sandbox ends the session.
- One sandbox can have more than one session at the same time. Each session has its own size.

#### Errors

The daemon answers an error before the upgrade, as an ordinary error with a status code and a code:

| Status | Code | Reason |
|---|---|---|
| 400 | `upgrade_required` | The request does not carry the two headers of the upgrade. The daemon starts nothing. |
| 400 | `invalid_request` | A size is not from 1 to 65535, a field is not known, or `env` sets a variable that the daemon sets. |
| 401 | `unauthorized` | The API key is absent or wrong. |
| 404 | `sandbox_not_found` | No sandbox has that id. |
| 409 | `sandbox_paused` | The sandbox is paused. Resume it first. |
| 501 | `unsupported` | The engine cannot give a program a terminal. Kubernetes answers this. |
| 503 | `daemon_stopping` | The daemon stops. It ends the sessions that it has, so it opens no new one. The sandboxes keep running. |

A control service also answers 501 with `unsupported`: open the session on the daemon of the cluster of the sandbox.
See [Through a control service](#through-a-control-service).

`curl` cannot drive this route: it sends a request and reads an answer, and a session is neither.
Two clients of the project speak the frames, and each is a short read:

- The CLI, `boxfork shell`. [cmd/boxfork/shell.go](../../cmd/boxfork/shell.go) is the whole command.
- The Go client, `client.Shell`. [internal/client/shell.go](../../internal/client/shell.go) writes and reads the frames.

The Python SDK and the TypeScript SDK do not have this route yet.

## Ports

### `POST /v1/sandboxes/{id}/ports/{port}`

Open a connection to a TCP port of a sandbox.
Use this route for a program in the sandbox that serves a port, such as an HTTP server or a WebSocket server.
Use [`POST /v1/sandboxes/{id}/exec`](#post-v1sandboxesidexec) for a command that runs and ends.

`{port}` is a whole number from 1 to 65535.
It is a port of the sandbox's own loopback, `127.0.0.1` or `::1`.
The bridge reaches a port of the sandbox. It is not a way into the networks that the sandbox can reach.

A connection is two streams that last, not a request and an answer.
On success the daemon answers `101 Switching Protocols`, and the connection then carries the bytes of that port in both directions.
There are no frames: each byte of the connection is a byte of the port.

Send these headers with the request:

| Header | Value |
|---|---|
| `Connection` | `Upgrade` |
| `Upgrade` | `boxfork-port` |

The daemon reads the two headers as the HTTP rules have them: the case does not matter, and `Connection` can carry more tokens.
A request without them gets 400 with the code `upgrade_required`, and the daemon starts nothing in the sandbox.

The route has no options, so the request body is empty.
A body with a field in it gets 400 with the code `invalid_request`.

#### What the connection carries

The connection is the connection to the port, and nothing is added to it:

- What the client sends goes to the port in the sandbox, byte for byte.
- What the program in the sandbox sends comes back, byte for byte.
- The end of what the client sends is the end of the input of the program. That program can still answer.
  A client says it with `shutdown` of the write side of its own connection.
  Over HTTPS the client shuts the write side of the socket under TLS down.
  The daemon reads that as the end of an input as well.
- The end of what the program sends ends the connection. The daemon closes the write side first, so the last bytes of the port reach the client.
  What the client sends after that is read away and dropped, until the client closes its own side or 10 seconds pass.
- Any other end of the connection is a **reset**. See [How the connection ends](#how-the-connection-ends).

The error output of the helper does not go into the stream.
The daemon writes it to its log, up to 4 KiB.

#### How the connection ends

The connection carries raw bytes, so the way it ends is the whole of what the daemon can say after the upgrade.
There are two ways, and a client must read them apart:

| The end | What it means |
|---|---|
| An ordinary end of the stream | The program in the sandbox closed its side of the connection. Every byte of its answer arrived. |
| A reset | The bridge did not end on its own. What arrived is not a whole answer. |

The daemon resets the connection for five ends:

- A sandbox that was killed or reset.
- A sandbox that reached its timeout.
- A daemon that stopped.
- A stream of the helper that was cut short.
- A helper that did not end with the exit status 0.

The exit status is how the daemon knows the first end from the last one.
The helper ends with 0 for one thing only: the program in the sandbox closed its side of the connection to the port.
A program that reset its connection gives another status.
A helper that a signal killed inside the sandbox, and a container that died by itself, give one as well.
The record of the sandbox says nothing about those three, because the daemon ended none of them.

So the daemon reads the status before it ends a bridge in the ordinary way.
It gives the engine 5 seconds for the status.
A status that does not arrive is not an ordinary end either.

**What an ordinary end does not promise.**
A daemon that is killed outright, with `SIGKILL` or by a crash of the machine, resets nothing.
The system closes its connections, and a client of HTTP then reads the end of its stream.
A closed connection of TCP holds nothing that tells that end from the end of a whole answer.
Over HTTPS the goodbye of TLS is absent, so a client that reads the TLS stream strictly reads a reset.
The sync client of the Python SDK is such a client.

Over HTTPS the two ends are the two ends of the TLS stream:

| The end | What the daemon sends |
|---|---|
| An ordinary end of the stream | The goodbye of TLS, `close_notify`, and then the end of the connection. |
| A reset | The reset of the connection under TLS, and no goodbye. |

So a TLS stream that ends with no `close_notify` in it did not end on its own.
A client must read it as a reset.
The Python SDK does this.
The daemon gives the write of the `close_notify` 5 seconds, which is the bound in Go.
A client that reads nothing for longer than that at the very end can thus miss it, and read a whole answer as a reset.

Some answers have no length of their own, such as an answer of HTTP/1.0.
A client of those reads to the end of the stream.
Such a client must not read a part of an answer as the whole of it.

A reset drops the bytes that the client did not read yet.
Those bytes are the end of an answer that is cut short in any case.

The clients of the project report the reset.
`boxfork port-forward` passes it on to its local client, and it writes the reason to its error output.
The Go client gives an error that wraps `client.ErrBridgeCut`, and the Python SDK raises `boxfork.BridgeCut`.

#### Why it answers before the upgrade

The daemon asks the sandbox to open the connection first, and it answers `101` only after the sandbox says that the port is open.
Thus a client that asks for a port with nothing on it reads an error with a code.
A daemon that answers `101` first hands over a connection and then closes it without a word.

#### The rules of the sandbox

A connection takes a lease on the sandbox, as a command and a terminal session do:

- It wakes a suspended sandbox.
- It keeps the sandbox from a suspension while it is open.
  The idle time of the sandbox starts again when it ends.
- The timeout of the sandbox still ends it.
- A kill or a reset of the sandbox ends it.
- One sandbox can have many connections at the same time, to one port or to several.

#### Errors

The daemon answers an error before the upgrade, as an ordinary error with a status code and a code:

| Status | Code | Reason |
|---|---|---|
| 400 | `upgrade_required` | The request does not carry the two headers of the upgrade. The daemon starts nothing. |
| 400 | `invalid_request` | `{port}` is not a whole number from 1 to 65535, or the body has a field in it. The daemon starts nothing. |
| 401 | `unauthorized` | The API key is absent or wrong. |
| 404 | `sandbox_not_found` | No sandbox has that id. |
| 409 | `sandbox_paused` | The sandbox is paused. Resume it first. |
| 409 | `sandbox_reset` | The sandbox was reset to a snapshot while the connection opened. |
| 409 | `helper_too_old` | The sandbox carries a helper of a build before this route, which does not know the command. Create the sandbox again, or make it again from a snapshot of it. |
| 500 | `internal` | The sandbox did not say whether the port is open. The message gives what went wrong: no answer in 30 seconds, an answer longer than 4 KiB with no end of a line, an answer that is neither `OK` nor `ERR`, or a helper that could not run at all. |
| 502 | `port_closed` | Nothing in the sandbox listens on that port. The message gives what the sandbox said. Start the program that serves the port, and then open the bridge again. |
| 501 | `unsupported` | This engine holds no connection that lasts into a sandbox. Kubernetes answers this. |
| 503 | `daemon_stopping` | The daemon stops. It ends the connections that it has, so it opens no new one. The sandboxes keep running. |

A sandbox can give the 500 to itself.
The code under test in it can replace the helper, and a helper that answers nothing gets this answer.
It reaches no other sandbox and no other client.

A control service also answers 501 with `unsupported`: open the connection on the daemon of the cluster of the sandbox.
See [Through a control service](#through-a-control-service).

#### Clients

`curl` cannot drive this route: it sends a request and reads an answer, and a connection to a port is neither.
These clients of the project speak it, and each is a short read:

- The CLI, `boxfork port-forward`. [cmd/boxfork/portforward.go](../../cmd/boxfork/portforward.go) is the whole command.
- The Python SDK, `Sandbox.forward` and `Sandbox.open_port`. See [python-sdk.md](python-sdk.md#ports).
- The Go client, `client.Bridge`. [internal/client/ports.go](../../internal/client/ports.go) opens the connection.

The TypeScript SDK does not have this route yet.

#### Example

This is the request and the answer of the upgrade. The bytes of the port follow the empty line, in both directions.

```text
POST /v1/sandboxes/sbx_7f3a/ports/8000 HTTP/1.1
Host: 127.0.0.1:7070
Authorization: Bearer abx_...
Connection: Upgrade
Upgrade: boxfork-port
Content-Length: 0

HTTP/1.1 101 Switching Protocols
Upgrade: boxfork-port
Connection: Upgrade

```

#### Limits

- A client that goes away without a word keeps the connection open.
  The daemon finds such a client when it next writes to it, which is the first thing the port sends after that.
  Where the port sends nothing, the timeout of the sandbox is what ends the connection.
  A terminal session has the same limit; [decisions.md](../decisions.md#26-a-port-bridge-is-an-exec-of-the-helper-on-one-connection-with-raw-bytes) gives the reason.
- A program in the sandbox that keeps its connection open after the end of its input keeps the bridge open as well.
- A connection of a client that breaks also reaches the program in the sandbox as the end of its input.
  The daemon closes its end of the stream of the helper for such a client.
  The helper reads that as the end of what the client sends.
  So a program that reads its input to the end and then answers can answer a request that is cut short.
  A protocol with a length or a terminator of its own, as HTTP and a WebSocket have, does not have this limit.
- The bridge carries TCP only. A port of UDP is not reached.

## Files

All file routes take a path in the sandbox. Give an absolute path.
If the sandbox is suspended, the daemon wakes it first. A paused sandbox gives 409 with `sandbox_paused`.

A file route can give the error codes `not_found`, `permission_denied`, `is_directory`, `not_directory`, `invalid_argument` and `io_error`.
See [Errors](#errors) for their status codes.

A file or a directory in the answers is an entry:

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The last part of the path. |
| `path` | string | The absolute path. |
| `type` | string | `file`, `dir`, `symlink` or `other`. |
| `size` | integer | The size in bytes. |
| `mode` | string | The permission bits as octal text, for example `0644`. |
| `mtime` | time | The time of the last change. |

### `GET /v1/sandboxes/{id}/files`

This route downloads one file.

| Query parameter | Default | Meaning |
|---|---|---|
| `path` | necessary | The path of the file. |

Status: 200. The body is the bytes of the file.

| Answer header | Meaning |
|---|---|
| `Content-Type` | `application/octet-stream` |
| `Content-Length` | The size of the file in bytes. |
| `X-Boxfork-Mode` | The permission bits as octal text, for example `0644`. |

- If the body is shorter than `Content-Length`, the download is not complete.
- The path must be a regular file. A directory gives `is_directory`. A different type gives `invalid_argument`.
- A file that reports a size of 0, for example in `/proc`, can have a maximum of 16 MiB of content.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" -o hello.py \
  "http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/files?path=/work/hello.py"
```

### `PUT /v1/sandboxes/{id}/files`

This route creates a file or replaces a file. The request body is the bytes of the file.

| Query parameter | Default | Meaning and limits |
|---|---|---|
| `path` | necessary | The path of the file. |
| `mode` | The mode of the file that exists, or `644` for a new file | Octal permission bits from `1` to `7777`, for example `755`. |

- The maximum size of the body is 4 GiB. A larger body gives 413 with `too_large`.
- The helper creates the directories of the path if they do not exist.
- The helper writes a temporary file and then renames it. A reader sees the full old file or the full new file.
- If the upload stops before the end, the helper discards the temporary file.

Status: 200.

| Field | Type | Meaning |
|---|---|---|
| `path` | string | The path from the request. |
| `size` | integer | The number of bytes that the helper wrote. |

```sh
curl -X PUT --data-binary @hello.py -H "Authorization: Bearer $BOXFORK_API_KEY" \
  "http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/files?path=/work/hello.py&mode=644"
```

```json
{"path":"/work/hello.py","size":15}
```

### `DELETE /v1/sandboxes/{id}/files`

This route removes a file, or a directory and all its contents.

| Query parameter | Default | Meaning |
|---|---|---|
| `path` | necessary | The path to remove. `/` is not permitted. |

Status: 204 without a body. A path that does not exist gives 404 with `not_found`.

```sh
curl -i -X DELETE -H "Authorization: Bearer $BOXFORK_API_KEY" \
  "http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/files?path=/work/old"
```

```
HTTP/1.1 204 No Content
```

### `GET /v1/sandboxes/{id}/files/stat`

This route describes one path. If the last part of the path is a symbolic link, the answer describes the link.

| Query parameter | Default | Meaning |
|---|---|---|
| `path` | necessary | The path to describe. |

Status: 200 with one entry.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" \
  "http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/files/stat?path=/work/hello.py"
```

```json
{"name":"hello.py","path":"/work/hello.py","type":"file","size":15,"mode":"0644","mtime":"2026-12-05T10:16:02.51Z"}
```

### `GET /v1/sandboxes/{id}/files/list`

This route lists the entries of one directory. It does not list the directories below it.

| Query parameter | Default | Meaning |
|---|---|---|
| `path` | necessary | The path of the directory. |

Status: 200. The body has one field, `entries`, an array of entries. An empty directory gives an empty array.
If the answer of the helper is larger than 32 MiB, the status is 422 with `too_large`.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" \
  "http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/files/list?path=/work"
```

```json
{
  "entries": [
    {"name":"data","path":"/work/data","type":"dir","size":4096,"mode":"0755","mtime":"2026-12-05T10:15:58.2Z"},
    {"name":"hello.py","path":"/work/hello.py","type":"file","size":15,"mode":"0644","mtime":"2026-12-05T10:16:02.51Z"}
  ]
}
```

### `POST /v1/sandboxes/{id}/files/mkdir`

This route makes a directory and the directories above it that do not exist. The mode of a new directory is `0755`.

| Field | Type | Default | Meaning |
|---|---|---|---|
| `path` | string | necessary | The path of the directory. |

Status: 204 without a body. A directory that exists is not an error.

```sh
curl -i -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/files/mkdir \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"path": "/work/data/raw"}'
```

```
HTTP/1.1 204 No Content
```

### `POST /v1/sandboxes/{id}/files/rename`

This route moves a file or a directory. The helper creates the directories of the target if they do not exist.

| Field | Type | Default | Meaning |
|---|---|---|---|
| `from` | string | necessary | The path that exists. |
| `to` | string | necessary | The new path. |

Status: 204 without a body.

```sh
curl -i -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/files/rename \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"from": "/work/hello.py", "to": "/work/src/main.py"}'
```

```
HTTP/1.1 204 No Content
```

## Snapshots and forks

A snapshot holds the files of a sandbox. It does not hold the processes or the memory.
A snapshot does not hold the contents of a mounted volume, or the directories in `unsaved_paths`.

### The snapshot object

| Field | Type | Meaning |
|---|---|---|
| `id` | string | The identifier of the snapshot. |
| `sandbox_id` | string | The sandbox that the snapshot came from. That sandbox can be gone. |
| `image` | string | The image of that sandbox. |
| `metadata` | object | The metadata from the request. Absent when empty. |
| `created_at` | time | The time when the engine completed the snapshot. |
| `temporary` | boolean | `true` for a snapshot that a fork or a suspension made. The daemon deletes it when the last sandbox from it is gone. Absent when `false`. |
| `excluded_paths` | array of strings | The directories of the sandbox that the snapshot does not contain. Absent when empty. |

### `POST /v1/sandboxes/{id}/snapshot`

This route saves the files of a sandbox as a snapshot. The sandbox continues after the snapshot.

| Field | Type | Default | Meaning |
|---|---|---|---|
| `metadata` | object of strings | none | Labels for the client. |

Status codes:

| Status | Code | Cause |
|---|---|---|
| 201 | | The body is the snapshot object. |
| 404 | `sandbox_not_found` | The sandbox does not exist. |
| 429 | `limit_reached` | The host is at its `--max-snapshots` limit. Delete a snapshot first. |
| 501 | `unsupported` | Snapshots do not work on this host. The message tells you why. |

- If the sandbox is suspended, the daemon wakes it first.
- If the client closes the connection, the daemon continues the snapshot for a maximum of 15 minutes.
- Temporary snapshots do not count for the `--max-snapshots` limit.

```sh
curl -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/snapshot \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"metadata": {"step": "deps-installed"}}'
```

```json
{
  "id": "snap_p4c6w2yzr7mq3b5d",
  "sandbox_id": "sbx_k3v7q2mzj5xw4n6a",
  "image": "python:3.12",
  "metadata": {"step": "deps-installed"},
  "created_at": "2026-12-05T10:18:44.907115Z"
}
```

### `POST /v1/sandboxes/{id}/fork`

This route makes one or more new sandboxes with the files of a sandbox that runs.
The daemon creates one temporary snapshot and creates each fork from it.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `count` | integer | 1 | The number of forks, from 1 to 64. 0 gives the default. |
| `timeout_seconds` | number | The default timeout of the daemon | The life of each fork. The limits are the same as for `POST /v1/sandboxes`. |
| `gpu` | integer, boolean or object | The number of GPUs of the original sandbox | The GPUs of each fork. The forms are the same as for `POST /v1/sandboxes`. `0` or `false` gives forks without a GPU. |
| `metadata` | object of strings | The metadata of the original sandbox | When present, it replaces the metadata of the original sandbox on each fork. |

Each fork gets these properties from the original sandbox:

- `cpus`, `memory_mb` and `network`
- the same mounted volumes: the forks and the original sandbox share each volume
- `suspend_after_seconds`

A fork has the files of the original sandbox. It has none of its processes.
The daemon does not keep `env`, and it does not send the `env` of the original sandbox for a fork.

Status codes:

| Status | Code | Cause |
|---|---|---|
| 201 | | All forks run. |
| 400 | `invalid_request` | A field is wrong. |
| 404 | `sandbox_not_found` | The sandbox does not exist. |
| 409 | `gpu_unavailable` | Each fork of a sandbox with a GPU needs its own free GPU. |
| 429 | `limit_reached` | The forks go above the `--max-sandboxes` limit. |
| 501 | `unsupported` | Snapshots do not work on this host. |

The answer has these fields:

| Field | Type | Meaning |
|---|---|---|
| `snapshot_id` | string | The temporary snapshot of the fork. |
| `sandboxes` | array | One sandbox object for each fork. |

- The fork is all or nothing. If one fork fails, the daemon removes the others and returns the error.
- The daemon creates a maximum of 8 forks at the same time.
- If the client closes the connection before the answer, the daemon kills the forks.

```sh
curl -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/fork \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"count": 2}'
```

```json
{
  "snapshot_id": "snap_d7k2m5xq4w6zr3pa",
  "sandboxes": [
    {
      "id": "sbx_a6r3n5wq2zk7m4xc",
      "image": "python:3.12",
      "state": "running",
      "isolation": "gvisor",
      "cpus": 2,
      "memory_mb": 1024,
      "network": true,
      "created_at": "2026-12-05T10:20:11.640318Z",
      "snapshot": "snap_d7k2m5xq4w6zr3pa",
      "expires_at": "2026-12-05T10:25:11.640318Z"
    },
    {
      "id": "sbx_t2x7c4mq6va5k3zn",
      "image": "python:3.12",
      "state": "running",
      "isolation": "gvisor",
      "cpus": 2,
      "memory_mb": 1024,
      "network": true,
      "created_at": "2026-12-05T10:20:11.655902Z",
      "snapshot": "snap_d7k2m5xq4w6zr3pa",
      "expires_at": "2026-12-05T10:25:11.655902Z"
    }
  ]
}
```

### `POST /v1/sandboxes/{id}/reset`

This route puts a sandbox back to the files of a snapshot. The sandbox keeps its ID.
Use it to start each episode of reinforcement learning from the same state.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `snapshot` | string | Necessary | The ID of the snapshot. It can be a snapshot of a different sandbox. |
| `env` | object of strings | None | Environment variables for the new container, on top of those that the snapshot holds. The limits are the same as for `POST /v1/sandboxes`. |

The daemon starts a new container from the snapshot. When it runs, the sandbox moves into it, and the daemon removes the old container.

- These stay: the ID, the timeout and `expires_at`, `cpus`, `memory_mb`, `network`, `metadata`, `suspend_after_seconds`, the volumes and the files in them, and the GPUs.
- These go: the files outside the volumes, all processes, and the kept connection.
- `image` and `snapshot` change to those of the snapshot. `state` is `running`, also for a sandbox that was suspended.
- A command or a file operation in progress fails with `sandbox_reset`. A streamed command ends with an `error` event with that code.
- A download of a file sent its status 200 before the reset. If its data started to arrive, the daemon closes the connection before `Content-Length` bytes arrive. Thus the client sees an incomplete download, not `sandbox_reset`.
- A command that arrives during the reset waits, and then runs in the new container.
- The daemon removes the old container before it answers.
- If the reset fails, the sandbox stays as it was, with its old container and its GPUs.
- A pool of the snapshot can give its container. The pool must have the same `cpus`, `memory_mb`, `network` and volumes. The sandbox must have no GPU, and the request no `env`.
- If the client closes the connection, the reset continues.

Status codes:

| Status | Code | Cause |
|---|---|---|
| 200 | | The sandbox runs on the snapshot. The answer is the sandbox object. |
| 400 | `invalid_request` | `snapshot` is missing, or a field is wrong. |
| 404 | `sandbox_not_found` | The sandbox does not exist. |
| 404 | `snapshot_not_found` | The snapshot does not exist, or its files are gone. |
| 409 | `sandbox_paused` | The sandbox is paused. Resume it first. |
| 409 | `gpu_unavailable` | The sandbox was suspended and no GPU is free for it. It stays suspended. |
| 502 | `gpu_check_failed` | The new container failed its GPU check. The sandbox stays as it was. |
| 409 | `sandbox_stuck` | A volume that the sandbox mounts is gone. |
| 501 | `unsupported` | The host cannot reset a sandbox. A cluster on Kubernetes gives this answer. |

```sh
curl -X POST http://127.0.0.1:7070/v1/sandboxes/sbx_k3v7q2mzj5xw4n6a/reset \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"snapshot": "snap_d7k2m5xq4w6zr3pa"}'
```

### `GET /v1/snapshots`

This route lists the snapshots, the oldest first. The list includes temporary snapshots. Status: 200.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" http://127.0.0.1:7070/v1/snapshots
```

```json
{
  "snapshots": [
    {
      "id": "snap_p4c6w2yzr7mq3b5d",
      "sandbox_id": "sbx_k3v7q2mzj5xw4n6a",
      "image": "python:3.12",
      "metadata": {"step": "deps-installed"},
      "created_at": "2026-12-05T10:18:44.907115Z"
    },
    {
      "id": "snap_d7k2m5xq4w6zr3pa",
      "sandbox_id": "sbx_k3v7q2mzj5xw4n6a",
      "image": "python:3.12",
      "created_at": "2026-12-05T10:20:11.213377Z",
      "temporary": true
    }
  ]
}
```

### `GET /v1/snapshots/{id}`

This route returns one snapshot object. Status: 200, or 404 with `snapshot_not_found`.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/snapshots/snap_p4c6w2yzr7mq3b5d
```

The answer is a snapshot object, as in the example of `POST /v1/sandboxes/{id}/snapshot`.

### `DELETE /v1/snapshots/{id}`

This route deletes the files of a snapshot.

| Status | Code | Cause |
|---|---|---|
| 204 | | The snapshot is gone. The answer has no body. |
| 404 | `snapshot_not_found` | The snapshot does not exist. |
| 409 | `in_use` | A sandbox from the snapshot exists, or a pool uses the snapshot. Kill the sandboxes or delete the pool first. |

```sh
curl -i -X DELETE -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/snapshots/snap_p4c6w2yzr7mq3b5d
```

```
HTTP/1.1 204 No Content
```

## Pools

A pool keeps a number of sandboxes started for one image or one snapshot.
When a client creates a sandbox that is the same as those of a pool, the daemon hands out a waiting sandbox.
Then the daemon starts a new waiting sandbox.

`POST /v1/sandboxes` gets a waiting sandbox only if all these conditions are true:

- The request has the image of the pool, written with the same text, or the snapshot of the pool.
- `cpus`, `memory_mb` and `network` are equal to those of the pool, after the defaults.
- The request has no `gpu`, no `env` and no `volumes`.

If no waiting sandbox is available, the daemon creates the sandbox in the usual way. A pool never makes a create fail.

### The pool object

| Field | Type | Meaning |
|---|---|---|
| `id` | string | The identifier of the pool. |
| `image` | string | The image of the sandboxes. Absent for a pool of a snapshot. |
| `snapshot` | string | The snapshot of the sandboxes. Absent for a pool of an image. |
| `size` | integer | The number of sandboxes that the pool keeps. |
| `cpus` | number | The CPU limit of each sandbox. |
| `memory_mb` | integer | The memory limit of each sandbox, in MiB. |
| `network` | boolean | `true` if the sandboxes have networking. |
| `created_at` | time | The time of creation. |
| `ready` | integer | The number of waiting sandboxes at this moment. |
| `last_error` | string | The reason why the daemon did not start the last sandbox of the pool. Absent when the last start was good. |

### `POST /v1/pools`

This route creates a pool. The daemon answers immediately and starts the sandboxes after the answer.
If a pool for the same image or snapshot, `cpus`, `memory_mb` and `network` exists, the route changes its size.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `image` | string | The default image of the daemon | The image of the sandboxes. The rules are the same as for `POST /v1/sandboxes`. |
| `snapshot` | string | none | A snapshot to start from. Do not give `image` and `snapshot` together. A temporary snapshot is not permitted. |
| `size` | integer | necessary | The number of sandboxes to keep. The minimum is 1. |
| `cpus` | number | 2 | CPU cores of each sandbox. |
| `memory_mb` | integer | 1024 | Memory of each sandbox in MiB. |
| `network` | boolean | `true` | `false` gives sandboxes without networking. |
| `placement` | object of strings | none | For a control service: the labels of the cluster of the pool. A daemon ignores it. |

Status codes:

| Status | Code | Cause |
|---|---|---|
| 201 | | The daemon created the pool. The body is the pool object. |
| 200 | | The pool was there. The daemon changed its size. The body is the pool object. |
| 400 | `invalid_request` | A field is wrong. |
| 404 | `snapshot_not_found` | The snapshot does not exist. |
| 429 | `limit_reached` | The sizes of all pools together go above the `--max-pooled` limit. The default limit is 64. |

```sh
curl -X POST http://127.0.0.1:7070/v1/pools \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"image": "python:3.12", "size": 8}'
```

```json
{
  "id": "pool_h5n2x7tva3kq6m4c",
  "image": "python:3.12",
  "size": 8,
  "cpus": 2,
  "memory_mb": 1024,
  "network": true,
  "created_at": "2026-12-05T10:30:00.004512Z",
  "ready": 0
}
```

Notes:

- A waiting sandbox has no timeout. The timeout clock starts when the daemon hands it out.
- Waiting sandboxes do not count for the `--max-sandboxes` limit.
- When a sandbox for a pool does not start, the daemon tries again after 30 seconds. `last_error` has the reason.

### `GET /v1/pools`

This route lists the pools, the oldest first. Status: 200.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" http://127.0.0.1:7070/v1/pools
```

```json
{
  "pools": [
    {
      "id": "pool_h5n2x7tva3kq6m4c",
      "image": "python:3.12",
      "size": 8,
      "cpus": 2,
      "memory_mb": 1024,
      "network": true,
      "created_at": "2026-12-05T10:30:00.004512Z",
      "ready": 8
    }
  ]
}
```

### `GET /v1/pools/{id}`

This route returns one pool object. Status: 200, or 404 with `pool_not_found`.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/pools/pool_h5n2x7tva3kq6m4c
```

The answer is a pool object, as in the example of `POST /v1/pools`.

### `PATCH /v1/pools/{id}`

This route changes the number of sandboxes that a pool keeps.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `size` | integer | necessary | The new number. The minimum is 1. To keep no sandboxes, delete the pool. |

Status: 200 with the pool object. 400 with `invalid_request`, 404 with `pool_not_found` or 429 with `limit_reached`.
If the new size is smaller, the daemon removes the waiting sandboxes that are too many.
The daemon does this after the answer, thus `ready` can be larger than `size` in the answer.

```sh
curl -X PATCH http://127.0.0.1:7070/v1/pools/pool_h5n2x7tva3kq6m4c \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"size": 4}'
```

```json
{
  "id": "pool_h5n2x7tva3kq6m4c",
  "image": "python:3.12",
  "size": 4,
  "cpus": 2,
  "memory_mb": 1024,
  "network": true,
  "created_at": "2026-12-05T10:30:00.004512Z",
  "ready": 8
}
```

### `DELETE /v1/pools/{id}`

This route deletes a pool and its waiting sandboxes. Sandboxes that the daemon handed out from the pool stay.

Status: 204 without a body, or 404 with `pool_not_found`.
If the client closes the connection, the daemon continues for a maximum of 2 minutes.

```sh
curl -i -X DELETE -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/pools/pool_h5n2x7tva3kq6m4c
```

```
HTTP/1.1 204 No Content
```

## Volumes

A volume is storage that stays when a sandbox goes. The engine keeps the volumes.
A sandbox mounts a volume through the `volumes` field of `POST /v1/sandboxes`.

### The volume object

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The name of the volume. |
| `created_at` | time | The time of creation. |
| `sandboxes` | array of strings | The identifiers of the sandboxes that mount the volume. |
| `default_path` | string | The path at which each new sandbox mounts the volume. Present only for a volume that `boxfork serve --volume` names. |

### `POST /v1/volumes`

This route creates an empty volume.

| Field | Type | Default | Meaning and limits |
|---|---|---|---|
| `name` | string | necessary | 1 to 63 characters: lower-case letters, digits, `.`, `_` and `-`. The first character is a letter or a digit. |
| `placement` | object of strings | none | For a control service: the labels of the cluster of the volume. A daemon ignores it. |

Status codes:

| Status | Code | Cause |
|---|---|---|
| 201 | | The body is the volume object. |
| 400 | `invalid_request` | The name is not permitted. |
| 409 | `already_exists` | A volume with that name exists. |
| 429 | `limit_reached` | The host is at its `--max-volumes` limit. |

```sh
curl -X POST http://127.0.0.1:7070/v1/volumes \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"name": "data"}'
```

```json
{"name":"data","created_at":"2026-12-05T10:40:12Z","sandboxes":[]}
```

### `GET /v1/volumes`

This route lists the volumes in the sequence of their names. Status: 200.
The list shows only the volumes that boxfork made.

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" http://127.0.0.1:7070/v1/volumes
```

```json
{
  "volumes": [
    {"name":"data","created_at":"2026-12-05T10:40:12Z","sandboxes":["sbx_k3v7q2mzj5xw4n6a"]},
    {"name":"models","created_at":"2026-12-04T08:02:51Z","sandboxes":[],"default_path":"/models"}
  ]
}
```

### `DELETE /v1/volumes/{name}`

This route deletes a volume and all its contents.

| Status | Code | Cause |
|---|---|---|
| 204 | | The volume is gone. The answer has no body. |
| 404 | `volume_not_found` | No volume has that name. |
| 409 | `in_use` | A sandbox mounts the volume, or the volume is a default volume of the daemon. A suspended sandbox also counts. |

```sh
curl -i -X DELETE -H "Authorization: Bearer $BOXFORK_API_KEY" \
  http://127.0.0.1:7070/v1/volumes/data
```

```
HTTP/1.1 204 No Content
```

## GPUs

### `GET /v1/gpus`

This route lists the GPUs of the host and their use. Status: 200.
The body has one field, `gpus`. On a host without a GPU, the array is empty.

| Field | Type | Meaning |
|---|---|---|
| `index` | integer | The index of the device. |
| `uuid` | string | The identifier that the driver gives the device. |
| `name` | string | The model name. |
| `memory_mb` | integer | The memory of the device in MiB. |
| `sandbox_id` | string | The sandbox that holds the device. Absent when no sandbox holds it. |
| `busy` | boolean | `true` if a program that is not boxfork uses the device. Absent when `false`. |
| `missing` | boolean | `true` if the driver does not list the device at this time. The GPU allocator does not give it to a sandbox. Absent when `false`. |
| `suspect` | boolean | `true` if the last sandbox that got the device failed the GPU check. The GPU allocator gives it only when no other device is free. Absent when `false`. |
| `memory_used_mb` | integer | The memory in use, in MiB. |
| `utilization_pct` | integer | The load of the device, in percent. |

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" http://127.0.0.1:7070/v1/gpus
```

```json
{
  "gpus": [
    {
      "index": 0,
      "uuid": "GPU-5b6c1d2e-8f3a-4c7b-9d1e-2a3b4c5d6e7f",
      "name": "NVIDIA A100-SXM4-40GB",
      "memory_mb": 40960,
      "sandbox_id": "sbx_k3v7q2mzj5xw4n6a",
      "memory_used_mb": 1320,
      "utilization_pct": 12
    },
    {
      "index": 1,
      "uuid": "GPU-0f9e8d7c-6b5a-4d3c-8b2a-1f0e9d8c7b6a",
      "name": "NVIDIA A100-SXM4-40GB",
      "memory_mb": 40960,
      "memory_used_mb": 0,
      "utilization_pct": 0
    }
  ]
}
```

This example shows the field names. Nobody did a test of the GPU routes on a machine with a real GPU.

## Tools

These two routes give a model the sandbox tools. The MCP server and the tool kit of the Python SDK use them.
[mcp-and-tools.md](mcp-and-tools.md) describes each tool, its arguments and its answer.

### `GET /v1/tools`

This route lists the tools. Status: 200. The body has one field, `tools`.

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The name of the tool. |
| `title` | string | A short title for a person. |
| `description` | string | The text that tells a model when to use the tool. |
| `input_schema` | object | The arguments, as JSON Schema. |
| `read_only` | boolean | `true` if the tool changes nothing. |
| `destructive` | boolean | `true` if the tool can destroy work. |
| `session_sandbox` | boolean | `true` if a session can supply `sandbox_id` when the model omits it. |
| `longest_seconds` | number | The longest time that one call can take. Present only for `sandbox_exec`. |

```sh
curl -H "Authorization: Bearer $BOXFORK_API_KEY" http://127.0.0.1:7070/v1/tools
```

```json
{
  "tools": [
    {
      "name": "sandbox_kill",
      "title": "Remove a sandbox",
      "description": "Stop a sandbox and delete everything in it. Its GPUs are freed. This cannot be undone; take a snapshot first if the files matter.",
      "input_schema": {
        "additionalProperties": false,
        "properties": {
          "sandbox_id": {"description": "The sandbox to remove.", "type": "string"}
        },
        "required": ["sandbox_id"],
        "type": "object"
      },
      "read_only": false,
      "destructive": true,
      "session_sandbox": false
    }
  ]
}
```

The example shows one of the ten tools.

### `POST /v1/tools/{name}`

This route does one tool call. The request body is the arguments of the call, a JSON object.
The maximum size of the body is 8 MiB.

This route does not supply a sandbox. A tool that works in a sandbox needs `sandbox_id` in the arguments.
The MCP server and the tool kit add the session rules.

Status codes:

| Status | Code | Cause |
|---|---|---|
| 200 | | The daemon did the call. A call that failed also gives 200, with `is_error` set. |
| 404 | `unknown_tool` | No tool has that name. |
| 413 | `too_large` | The body is larger than 8 MiB. |

The answer has these fields:

| Field | Type | Meaning |
|---|---|---|
| `text` | string | The result, as text for a model. |
| `data` | object | The same result as values for a program. Absent when the call has none. |
| `is_error` | boolean | `true` if the call did not do the work. `text` then gives the reason. |
| `code` | string | The type of the failure, for example `sandbox_not_found`. Absent when the call was good. |
| `created` | array of strings | The sandboxes that this call created. Absent when empty. |
| `removed` | array of strings | The sandboxes that this call killed. Absent when empty. |

```sh
curl -X POST http://127.0.0.1:7070/v1/tools/sandbox_exec \
  -H "Authorization: Bearer $BOXFORK_API_KEY" \
  -d '{"sandbox_id": "sbx_k3v7q2mzj5xw4n6a", "command": "echo hello"}'
```

```json
{
  "text": "exit code: 0\nstdout:\nhello",
  "data": {"exit_code": 0, "sandbox_id": "sbx_k3v7q2mzj5xw4n6a", "stderr": "", "stdout": "hello\n"},
  "is_error": false
}
```

If the client closes the connection before the answer, the daemon kills the sandboxes that the call created.

## Through a control service

A control service, `boxfork-control`, serves this API for many daemons.
Each daemon is in one cluster. Each cluster has a name and labels.
[../clusters.md](../clusters.md) tells you how to set it up.
This section gives the differences for a client.

The control service has its own API key. A client sends that key, not the key of a daemon.

A create puts the new object in one cluster:

- `POST /v1/sandboxes`, `POST /v1/pools` and `POST /v1/volumes` take the field `placement`. The cluster must have each label of `placement` with the same value.
- A sandbox with a GPU goes only to a cluster that reported that number of GPUs of the model.
- A sandbox from a snapshot goes to the cluster of the snapshot. A sandbox goes to the cluster of each volume that it mounts.
- A fork stays in the cluster of the sandbox.
- If two or more clusters match, the control service tries the connected clusters first. For a GPU, it tries first the cluster with the most free GPUs. Without a GPU, it tries first the cluster with the fewest GPUs, then the cluster with the fewest sandboxes.

A request for an object that exists goes to the cluster of that object. The answer comes back as the daemon sends it, also a streamed command.

These routes are different:

| Route | Through a control service |
|---|---|
| `GET /v1/health` | The control service answers. It does not ask the clusters. |
| `GET /v1/info` | The control service asks each cluster. `gpus` and `sandboxes` are the sums. A guarantee such as `network_isolated` is `true` only if each cluster that answered has it. `engine` is `boxfork-control`. |
| `GET /v1/sandboxes`, `GET /v1/snapshots`, `GET /v1/pools`, `GET /v1/volumes`, `GET /v1/gpus` | The control service asks each cluster and merges the lists. If a cluster did not answer in 3 seconds, the answer has the field `unreachable`: the names of those clusters. |
| `GET /v1/volumes` | A volume name that is in two or more clusters is one item. Its `sandboxes` are from all of them. |
| `POST /v1/volumes` | A name that exists in a cluster gets `already_exists`. |
| `DELETE /v1/volumes/{name}` | The control service deletes the volume in each cluster that has it. |
| `POST /v1/pools` | A pool with the same shape in a different cluster is a different pool. Use `PATCH /v1/pools/{id}` to change the size of a pool. |
| `POST /v1/sandboxes/{id}/shell` | 501 with `unsupported`. Each other call is one request and one answer, which the control service forwards or reads whole. A session is a connection that lasts as long as the person types, and nothing proves that the connection of a cluster stays open that long. Open the session on the daemon of the cluster of the sandbox. `GET /v1/clusters` gives the name of that cluster; it gives no address, and the control service knows none. |
| `GET /v1/tools` | The control service answers with its own list. |
| `POST /v1/tools/{name}` | The call goes to the cluster of its `sandbox_id`. `sandbox_create` goes to a cluster as a create does, without `placement`. `sandbox_list` and `gpu_list` ask each cluster. |
| `GET /v1/clusters` | Only on a control service: the clusters, their labels, their connections and the GPUs that each reported. |
| `GET /v1/join` | Only on a control service: a daemon opens its connections here. It sends a join token, not the API key. See [../internals/control.md](../internals/control.md). |

A request waits for a cluster without an open connection. The wait is 30 seconds, or the `--wait` value of `boxfork-control serve`.
Then the answer is `cluster_unavailable`.
The wait starts when the cluster lost its last connection. Thus a request for a cluster that is away for a long time gets the answer at once.

## The process isolation mode

A daemon that runs with `--isolation process` makes no container.
Each sandbox is a folder and a Linux user of its own, and `GET /v1/info` reports the isolation `process`.

The page [../security.md](../security.md#the-process-isolation-mode) gives what keeps two sandboxes apart there, and what the mode does not protect.
The page [configuration.md](configuration.md#the-process-mode) gives the mode as an operator sees it.

Most routes work as they do in the other modes.
This holds for commands, a terminal session, a port bridge, a snapshot, a fork, a reset, a pool and a volume.
A file route reads each path that the user of the sandbox can read.
It writes only in the folder of the sandbox and in its writable volumes.
These requests are the exceptions, and each message says why:

| Request | Answer |
|---|---|
| `POST /v1/sandboxes` with an `image` that is not `process:local` | 501 `unsupported`. A sandbox runs the programs of the container that the daemon runs in, so the only image is `process:local`. Put what a sandbox needs in that container. |
| `POST /v1/sandboxes` or `POST /v1/pools` with `cpus` or `memory_mb` | 400 `invalid_request`. The control groups of the container are read-only, so nothing holds a sandbox to a limit of either. Leave both out. A sandbox and a pool report 0 for both, which means no limit. |
| `POST /v1/sandboxes` when the daemon has no user or no range of ports left | 429 `limit_reached`. The window of ports, in ranges of 32, holds a maximum of 711 sandboxes at one time with the default ephemeral ports of the kernel. `kernel.ports_from` and `kernel.ports_to` give the window. [configuration.md](configuration.md#values-without-a-flag) gives the window of users. |
| `POST /v1/sandboxes` with `network: false`, on a kernel that governs no port | 501 `unsupported`. What keeps the network from such a sandbox is Landlock, which refuses each TCP connection and each port but the sandbox's own. The field `kernel.ports` of `GET /v1/info` says if the kernel governs ports. |
| `POST /v1/sandboxes` with a volume at a path that another volume has on the machine | 501 `unsupported`. A volume is a folder of the machine, reached at the path of the mount through a link. |
| A file route that writes, makes a directory, removes or renames outside the folder of the sandbox and its writable volumes | 403 `permission_denied`. The message names the folder and the writable volumes. The field `workdir` of the sandbox names the folder. |
| `POST /v1/sandboxes/{id}/shell` with a `cwd` that is not the folder of the sandbox | 501 `unsupported`. The working directory of a sandbox is its folder. |
| `POST /v1/sandboxes/{id}/ports/{port}` for a port outside the range of the sandbox | 400 `invalid_request`. The message names the range of the sandbox. Each sandbox has a range of its own, and the variables `BOXFORK_PORT`, `BOXFORK_PORT_MIN` and `BOXFORK_PORT_MAX` in the sandbox give it. |

`boxfork run` of the CLI reads `GET /v1/info` first, and it refuses a daemon of this mode before it makes a sandbox.
A run copies a project into `/work`, and a sandbox of this mode writes only in its folder.
[cli.md](cli.md#boxfork-run) gives the steps to use instead.

While the daemon saves the files of a sandbox for a snapshot, a fork or a reset, that sandbox takes no command.
The processes of the sandbox are stopped for that moment, and a command starts a process that the copy does not catch.
The daemon refuses the command, and the message says that the sandbox `takes no command while its files are being saved`.
A pause and a resume of the sandbox in that moment are refused as well.

A reset ends each process of the sandbox. A command that the reset ended gets the exit status 137, which is 128 and the number of `SIGKILL`.

Two fields of `GET /v1/info` read differently in this mode:

- `engine` is `process` and `engine_version` is the release of the kernel. There is no container engine.
- `name_servers_from` is `the container the daemon runs in`, and `name_servers` is absent.
  Each sandbox reads the resolver file of the container that the daemon runs in.
  `--dns` is refused in this mode, because that file is one file for all the sandboxes.

## Limits

| Limit | Value |
|---|---|
| JSON request body | 8 MiB |
| File upload | 4 GiB |
| `stdout` and `stderr` of a command without a stream | 4 MiB each |
| Answer of the helper for a file operation | 32 MiB |
| Content of a file that reports a size of 0 | 16 MiB |
| Forks in one call | 64 |
| Volumes in one sandbox | 16 |
| Characters in the name of a volume | 63 |
| Minimum of `suspend_after_seconds`, when not 0 | 10 |
| Waiting sandboxes in all pools | 64, or the `--max-pooled` value |

The API has no flag to change the first five limits.

## Not proven

- The GPU fields and the error `gpu_unavailable` ran on one NVIDIA L4, through the CLI ([gcp.md](../gcp.md#what-ran-on-a-real-project)). A GPU request by model or by memory ran only against stand-ins.
- The examples on this page show the correct field names. A person wrote the values in them by hand.
- The control service ran only with daemons on the test engine on one machine. See [../internals/control.md](../internals/control.md).
