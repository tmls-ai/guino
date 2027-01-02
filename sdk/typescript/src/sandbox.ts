import type {
  SandboxConfig,
  SandboxInfo,
  ExecResult,
  ExecOptions,
  FileInfo,
  SnapshotInfo,
  SandboxStats,
  ApiErrorResponse,
} from "./types.js";

/** Error thrown when an API request fails. */
export class GuinoError extends Error {
  /** Names the failure, such as "not_found"; absent when the server gives it no name. */
  readonly code?: string;
  /** What an exec that timed out (408) had printed on stdout until then. */
  readonly stdout?: string;
  /** What an exec that timed out (408) had printed on stderr until then. */
  readonly stderr?: string;
  /** True when that output was longer than the server keeps. */
  readonly truncated?: boolean;
  /** With `kill_on_timeout`: whether the command that timed out was ended. */
  readonly killed?: boolean;

  constructor(
    public readonly statusCode: number,
    message: string,
    body: Partial<ApiErrorResponse> = {},
  ) {
    super(message);
    this.name = "GuinoError";
    this.code = body.code;
    this.stdout = body.stdout;
    this.stderr = body.stderr;
    this.truncated = body.truncated;
    this.killed = body.killed;
  }
}

async function apiError(response: Response): Promise<GuinoError> {
  let message = `API error (${response.status})`;
  let body: ApiErrorResponse | undefined;
  try {
    body = (await response.json()) as ApiErrorResponse;
    if (body.error) {
      message = `API error (${response.status}): ${body.error}`;
    }
  } catch {
    // If we cannot parse JSON, use the status text
    message = `API error (${response.status}): ${response.statusText}`;
  }
  return new GuinoError(response.status, message, body ?? {});
}

/** Internal HTTP helper shared by manager and sandbox instances. */
class HttpClient {
  constructor(
    private readonly baseUrl: string,
    private readonly headers: Record<string, string>,
  ) {}

  async request<T>(
    method: string,
    path: string,
    body?: unknown,
  ): Promise<T> {
    const url = `${this.baseUrl}${path}`;
    const init: RequestInit = {
      method,
      headers: { ...this.headers },
    };

    if (body !== undefined) {
      (init.headers as Record<string, string>)["Content-Type"] =
        "application/json";
      init.body = JSON.stringify(body);
    }

    const response = await fetch(url, init);

    if (!response.ok) {
      throw await apiError(response);
    }

    return response.json() as Promise<T>;
  }

  async requestRaw(method: string, path: string): Promise<ArrayBuffer> {
    const url = `${this.baseUrl}${path}`;
    const response = await fetch(url, {
      method,
      headers: { ...this.headers },
    });

    if (!response.ok) {
      throw await apiError(response);
    }

    return response.arrayBuffer();
  }

  async requestRawBody(
    method: string,
    path: string,
    body: string | Uint8Array,
  ): Promise<void> {
    const url = `${this.baseUrl}${path}`;
    const response = await fetch(url, {
      method,
      headers: {
        ...this.headers,
        "Content-Type": "application/octet-stream",
      },
      // Both arms are valid BodyInit at runtime (Bun/Node fetch). The cast
      // works around TS 5.7's generic Uint8Array<ArrayBufferLike> not being
      // assignable to the lib's BodyInit under this tsconfig (no @types/node /
      // DOM lib). Web-standard and dependency-free — no Node Buffer.
      body: body as BodyInit,
    });

    if (!response.ok) {
      throw await apiError(response);
    }
  }

  async requestNoContent(method: string, path: string): Promise<void> {
    const url = `${this.baseUrl}${path}`;
    const response = await fetch(url, {
      method,
      headers: { ...this.headers },
    });

    if (!response.ok) {
      throw await apiError(response);
    }
  }
}

/**
 * Represents an active sandbox with methods to interact with it.
 * Obtained via `SandboxManager.create()` or `SandboxManager.get()`.
 */
export class Sandbox {
  private readonly http: HttpClient;
  private readonly requireFeature: (feature: string) => Promise<void>;

  /** Unique identifier of this sandbox. */
  readonly id: string;

  /** Docker image used by this sandbox. */
  readonly image: string;

  /** Current status of this sandbox. */
  readonly status: string;

  /** When this sandbox was created. */
  readonly createdAt: string;

  /** The labels this sandbox was created with. */
  readonly labels: Record<string, string>;

  constructor(
    info: SandboxInfo,
    http: HttpClient,
    requireFeature: (feature: string) => Promise<void>,
  ) {
    this.requireFeature = requireFeature;
    this.id = info.id;
    this.image = info.image;
    this.status = info.status;
    this.createdAt = info.created_at;
    this.labels = info.labels ?? {};
    this.http = http;
  }

  /**
   * Execute a command inside the sandbox.
   * @param cmd - Command and arguments as an array of strings.
   * @param options - Optional execution options (env, workdir, timeout,
   * kill_on_timeout).
   * @returns The execution result with exit code, stdout, and stderr.
   */
  async exec(cmd: string[], options?: ExecOptions): Promise<ExecResult> {
    const body: Record<string, unknown> = { cmd };
    if (options?.env) body.env = options.env;
    if (options?.workdir) body.workdir = options.workdir;
    if (options?.timeout) body.timeout = options.timeout;
    if (options?.kill_on_timeout) {
      await this.requireFeature("exec_kill_on_timeout");
      body.kill_on_timeout = true;
    }

    return this.http.request<ExecResult>(
      "POST",
      `/api/v1/sandboxes/${this.id}/exec`,
      body,
    );
  }

  /**
   * Read a file from the sandbox.
   * @param path - Absolute path to the file inside the sandbox.
   * @returns The file content as a string.
   */
  async readFile(path: string): Promise<string> {
    const encodedPath = encodeURIComponent(path);
    const buffer = await this.http.requestRaw(
      "GET",
      `/api/v1/sandboxes/${this.id}/files?path=${encodedPath}`,
    );
    return new TextDecoder().decode(buffer);
  }

  /**
   * Write a file to the sandbox.
   * @param path - Absolute path where the file should be written.
   * @param content - Content to write to the file.
   */
  async writeFile(path: string, content: string | Uint8Array): Promise<void> {
    const encodedPath = encodeURIComponent(path);
    await this.http.requestRawBody(
      "PUT",
      `/api/v1/sandboxes/${this.id}/files?path=${encodedPath}`,
      content,
    );
  }

  /**
   * List files in a directory inside the sandbox.
   * @param path - Absolute path to the directory (defaults to "/").
   * @returns Array of file metadata.
   */
  async listFiles(path = "/"): Promise<FileInfo[]> {
    const encodedPath = encodeURIComponent(path);
    return this.http.request<FileInfo[]>(
      "GET",
      `/api/v1/sandboxes/${this.id}/files/list?path=${encodedPath}`,
    );
  }

  /**
   * Create a directory inside the sandbox.
   * @param path - Absolute path of the directory to create.
   */
  async mkdir(path: string): Promise<void> {
    const encodedPath = encodeURIComponent(path);
    await this.http.requestNoContent(
      "POST",
      `/api/v1/sandboxes/${this.id}/files/mkdir?path=${encodedPath}`,
    );
  }

  /**
   * Remove a file or directory from the sandbox.
   * @param path - Absolute path to remove.
   */
  async removeFile(path: string): Promise<void> {
    const encodedPath = encodeURIComponent(path);
    await this.http.requestNoContent(
      "DELETE",
      `/api/v1/sandboxes/${this.id}/files?path=${encodedPath}`,
    );
  }

  /**
   * Create a snapshot of the current sandbox state.
   * @param name - Human-readable name for the snapshot.
   * @returns Snapshot metadata.
   */
  async snapshot(name: string): Promise<SnapshotInfo> {
    return this.http.request<SnapshotInfo>(
      "POST",
      `/api/v1/sandboxes/${this.id}/snapshots`,
      { name },
    );
  }

  /**
   * List all snapshots of this sandbox.
   * @returns Array of snapshot metadata.
   */
  async listSnapshots(): Promise<SnapshotInfo[]> {
    return this.http.request<SnapshotInfo[]>(
      "GET",
      `/api/v1/sandboxes/${this.id}/snapshots`,
    );
  }

  /**
   * Get resource usage statistics for this sandbox.
   * @returns Current resource usage stats.
   */
  async stats(): Promise<SandboxStats> {
    return this.http.request<SandboxStats>(
      "GET",
      `/api/v1/sandboxes/${this.id}/stats`,
    );
  }

  /**
   * Stop this sandbox (keeps it around for restart).
   */
  async stop(): Promise<void> {
    await this.http.request(
      "POST",
      `/api/v1/sandboxes/${this.id}/stop`,
    );
  }

  /**
   * Permanently destroy this sandbox.
   */
  async destroy(): Promise<void> {
    await this.http.requestNoContent(
      "DELETE",
      `/api/v1/sandboxes/${this.id}`,
    );
  }
}

/**
 * Manages sandbox lifecycle operations.
 * Access via `Guino.sandbox`.
 */
export class SandboxManager {
  /** @internal */
  readonly http: HttpClient;

  /**
   * Server capability tokens, lazily fetched and cached on the first
   * successful probe (null until then so a transient failure is retried).
   * A missing token means "unsupported" — this is a capability hint only,
   * NOT an authentication or authorization signal.
   */
  private features: Set<string> | null = null;

  constructor(baseUrl: string, headers: Record<string, string>) {
    this.http = new HttpClient(baseUrl, headers);
  }

  private wrap(info: SandboxInfo): Sandbox {
    return new Sandbox(info, this.http, (f) => this.requireFeature(f));
  }

  /**
   * Fail fast if the server does not advertise `feature`. Lazy and scoped:
   * only invoked when the corresponding option is actually used, so servers
   * that predate a feature keep working for everything else.
   */
  private async requireFeature(feature: string): Promise<void> {
    if (this.features === null) {
      const v = await this.http.request<{ features?: string[] }>(
        "GET",
        "/api/v1/version",
      );
      this.features = new Set(v.features ?? []);
    }
    if (!this.features.has(feature)) {
      throw new GuinoError(
        0,
        `server does not advertise the "${feature}" feature; upgrade Guino or omit ${feature}`,
      );
    }
  }

  /**
   * Create a new sandbox.
   * @param config - Sandbox configuration including image, env, resources, etc.
   * @returns A Sandbox instance ready for interaction.
   */
  async create(config: SandboxConfig): Promise<Sandbox> {
    if (config.network_mode) {
      await this.requireFeature("network_mode");
    }
    const info = await this.http.request<SandboxInfo>(
      "POST",
      "/api/v1/sandboxes",
      config,
    );
    return this.wrap(info);
  }

  /**
   * List sandboxes.
   * @param options - `labels` lists only the sandboxes that carry every one of them.
   * @returns Array of Sandbox instances.
   */
  async list(options?: { labels?: Record<string, string> }): Promise<Sandbox[]> {
    const query = new URLSearchParams(
      Object.entries(options?.labels ?? {}).map(([k, v]) => ["label", `${k}=${v}`]),
    ).toString();
    // A server without the filter would ignore it and list every sandbox.
    if (query) await this.requireFeature("label_filter");
    const infos = await this.http.request<SandboxInfo[]>(
      "GET",
      query ? `/api/v1/sandboxes?${query}` : "/api/v1/sandboxes",
    );
    return infos.map((info) => this.wrap(info));
  }

  /**
   * Get a sandbox by ID.
   * @param id - Sandbox ID.
   * @returns A Sandbox instance.
   */
  async get(id: string): Promise<Sandbox> {
    const info = await this.http.request<SandboxInfo>(
      "GET",
      `/api/v1/sandboxes/${id}`,
    );
    return this.wrap(info);
  }

  /**
   * Destroy a sandbox by ID.
   * @param id - Sandbox ID to destroy.
   */
  async destroy(id: string): Promise<void> {
    await this.http.requestNoContent(
      "DELETE",
      `/api/v1/sandboxes/${id}`,
    );
  }

  /**
   * Restore a sandbox from a snapshot.
   * @param snapshotId - Snapshot ID to restore from.
   * @returns A new Sandbox instance created from the snapshot.
   */
  async restoreSnapshot(snapshotId: string): Promise<Sandbox> {
    const result = await this.http.request<SandboxInfo>(
      "POST",
      `/api/v1/snapshots/${snapshotId}/restore`,
    );
    return this.wrap(result);
  }

  /**
   * Delete a snapshot.
   * @param snapshotId - Snapshot ID to delete.
   */
  async deleteSnapshot(snapshotId: string): Promise<void> {
    await this.http.requestNoContent(
      "DELETE",
      `/api/v1/snapshots/${snapshotId}`,
    );
  }
}

/** @deprecated Use GuinoError. This alias is retained for the 0.1.x transition. */
export { GuinoError as DenError };
