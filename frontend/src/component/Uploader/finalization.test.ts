import { beforeEach, describe, expect, it, vi } from "vitest";
import { PolicyType } from "../../api/explorer.ts";

vi.mock("../../component/Common/Snackbar/snackbar.tsx", () => ({
  DefaultCloseAction: () => null,
}));
vi.mock("../../i18n.ts", () => ({
  default: {
    exists: () => false,
    t: (k: string) => k,
  },
}));

vi.mock("../../redux/store.ts", () => ({
  store: {
    getState: () => ({
      siteConfig: {
        basic: {
          config: { upload_dedup: true },
        },
      },
    }),
  },
}));

const createUploadSessionMock = vi.fn();
const deleteUploadSessionMock = vi.fn().mockResolvedValue(undefined);
vi.mock("./core/api", () => ({
  createUploadSession: (...args: unknown[]) => createUploadSessionMock(...args),
  deleteUploadSession: (...args: unknown[]) => deleteUploadSessionMock(...args),
}));

const resumeCache = new Map<string, unknown>();
vi.mock("./core/utils/helper.ts", async () => {
  const actual = await vi.importActual<typeof import("./core/utils/helper.ts")>("./core/utils/helper.ts");
  return {
    ...actual,
    sha256File: vi.fn().mockResolvedValue("a".repeat(64)),
    getResumeCtx: vi.fn((task: { dst: string; name: string }) => {
      const val = resumeCache.get(`${task.dst}/${task.name}`);
      return val ? structuredClone(val) : null;
    }),
    setResumeCtx: vi.fn((task: { dst: string; name: string }) => {
      resumeCache.set(`${task.dst}/${task.name}`, structuredClone(task));
    }),
    removeResumeCtx: vi.fn((task: { dst: string; name: string }) => {
      resumeCache.delete(`${task.dst}/${task.name}`);
    }),
  };
});

import Chunk, { ChunkInfo } from "./core/uploader/chunk.ts";
import { Status } from "./core/uploader/base.ts";
import { AxiosError } from "axios";
import { HTTPError, LocalChunkUploadError, LOCK_CONFLICT_ERROR_CODE } from "./core/errors/index.ts";
import type { Task } from "./core/types.ts";

class TestChunkUploader extends Chunk {
  public uploadChunkImpl: (info: ChunkInfo, reportLoaded: (n: number) => void) => Promise<unknown> = async () => {};

  constructor(task: Task) {
    super(task, { logger: { level: 0 } } as never);
    this.retryBaseDelayMs = 5;
    this.finalizationRetryCapMs = 20;
  }

  protected async uploadChunk(chunkInfo: ChunkInfo) {
    return this.uploadChunkImpl(chunkInfo, (loaded) => {
      this.updateChunkProgress(loaded, chunkInfo.index);
    });
  }

  public triggerSetError(e: Error) {
    this.setError(e);
  }

  public setRetryBaseDelayMs(ms: number) {
    this.retryBaseDelayMs = ms;
  }
}

function makeTask(content = "0123456789abcdefghij"): Task {
  const file = new File([content], "video.bin", { type: "application/octet-stream", lastModified: 1700000000000 });
  return {
    type: 0 as never,
    policy: { id: "p1", name: "local", type: PolicyType.local, encryption: false, max_size: 0 } as never,
    dst: "cloudreve://my",
    name: "video.bin",
    file,
    blob: file,
    size: file.size,
    chunkProgress: [],
    resumed: false,
    session: {
      session_id: "sess-1",
      uri: "cloudreve://my/video.bin",
      chunk_size: 10,
      expires: Date.now() + 3600_000,
    } as never,
  };
}

function lockConflictErr(index: number) {
  return new LocalChunkUploadError({ data: null, code: LOCK_CONFLICT_ERROR_CODE, msg: "Lock conflict" }, index);
}

describe("Chunk finalization 40073 handling, ack tracking, and cancel safety", () => {
  beforeEach(() => {
    resumeCache.clear();
    createUploadSessionMock.mockReset();
    deleteUploadSessionMock.mockClear();
    createUploadSessionMock.mockResolvedValue({
      session_id: "sess-1",
      uri: "cloudreve://my/video.bin",
      chunk_size: 10,
      expires: Date.now() + 3600_000,
    });
  });

  it("retries 40073 finalization conflicts cleanly, marks ack only after 200, and never cancels session", async () => {
    const task = makeTask();
    const u = new TestChunkUploader(task);
    let finalAttempts = 0;
    u.uploadChunkImpl = async (info, reportLoaded) => {
      reportLoaded(info.chunk.size);
      if (info.index === 1) {
        finalAttempts++;
        if (finalAttempts <= 2) {
          throw lockConflictErr(1);
        }
      }
    };

    await u.run();

    expect(finalAttempts).toBe(3);
    expect(u.status).toBe(Status.finished);
    expect(u.task.chunkProgress.map((c) => c.acknowledged)).toEqual([true, true]);
    expect(deleteUploadSessionMock).not.toHaveBeenCalled();
    expect(resumeCache.size).toBe(0);
  });

  it("preserves resume context and does NOT delete server session when 40073 exhausts bounded retries", async () => {
    const task = makeTask();
    const u = new TestChunkUploader(task);
    let finalAttempts = 0;
    u.uploadChunkImpl = async (info, reportLoaded) => {
      reportLoaded(info.chunk.size);
      if (info.index === 1) {
        finalAttempts++;
        throw lockConflictErr(1);
      }
    };

    let caught: Error | undefined;
    try {
      await u.run();
    } catch (e) {
      caught = e as Error;
    }

    expect(caught).toBeInstanceOf(LocalChunkUploadError);
    expect(finalAttempts).toBe(11); // initial + 10 bounded finalization retries
    u.triggerSetError(caught!);
    expect(u.status).toBe(Status.error);
    expect(deleteUploadSessionMock).not.toHaveBeenCalled();

    // Resume cache must retain chunk 0 acknowledged and chunk 1 unacknowledged with loaded=0.
    const cached = resumeCache.get("cloudreve://my/video.bin") as Task;
    expect(cached).toBeDefined();
    expect(cached.chunkProgress[0].acknowledged).toBe(true);
    expect(cached.chunkProgress[1].acknowledged).toBe(false);
    expect(cached.chunkProgress[1].loaded).toBe(0);
  });

  it("does NOT retry permanent integrity errors (hash mismatch / ParamErr)", async () => {
    const task = makeTask();
    const u = new TestChunkUploader(task);
    let finalAttempts = 0;
    u.uploadChunkImpl = async (info, reportLoaded) => {
      reportLoaded(info.chunk.size);
      if (info.index === 1) {
        finalAttempts++;
        throw new LocalChunkUploadError({ data: null, code: 40001, msg: "hash mismatch" }, 1);
      }
    };

    let caught: unknown;
    try {
      await u.run();
    } catch (e) {
      caught = e;
    }
    expect(caught).toBeInstanceOf(LocalChunkUploadError);
    expect((caught as LocalChunkUploadError).Code()).toBe(40001);
    expect((caught as LocalChunkUploadError).Message()).toMatch(/hash mismatch/i);
    expect(finalAttempts).toBe(1);
  });

  it("aborts promptly on explicit user cancellation during 40073 retry backoff", async () => {
    const task = makeTask();
    const u = new TestChunkUploader(task);
    u.setRetryBaseDelayMs(200);
    let finalAttempts = 0;
    u.uploadChunkImpl = async (info, reportLoaded) => {
      reportLoaded(info.chunk.size);
      if (info.index === 1) {
        finalAttempts++;
        setTimeout(() => void u.cancel(), 15);
        throw lockConflictErr(1);
      }
    };

    await expect(u.run()).rejects.toThrow(/cancel/i);
    expect(finalAttempts).toBe(1);
  });

  it("re-sends unacknowledged final chunk on resume even when cached loaded === chunk.size", async () => {
    const task = makeTask();
    const cachedTask = makeTask();
    cachedTask.sourceSha256 = "a".repeat(64);
    cachedTask.chunkProgress = [
      { index: 0, loaded: 10, acknowledged: true },
      { index: 1, loaded: 10, acknowledged: false },
    ];
    resumeCache.set("cloudreve://my/video.bin", cachedTask);

    const u = new TestChunkUploader(task);
    const sentIndices: number[] = [];
    u.uploadChunkImpl = async (info, reportLoaded) => {
      sentIndices.push(info.index);
      reportLoaded(info.chunk.size);
    };

    await u.run();

    expect(sentIndices).toEqual([1]);
    expect(u.status).toBe(Status.finished);
    expect(u.resumedBaselineBytes).toBe(10);
    expect(u.task.chunkProgress.map((c) => c.acknowledged)).toEqual([true, true]);
  });

  it("re-sends legacy cached chunks lacking explicit acknowledged flag instead of skipping completion", async () => {
    const task = makeTask();
    const cachedTask = makeTask();
    cachedTask.sourceSha256 = "a".repeat(64);
    cachedTask.chunkProgress = [
      { index: 0, loaded: 10 },
      { index: 1, loaded: 10 },
    ];
    resumeCache.set("cloudreve://my/video.bin", cachedTask);

    const u = new TestChunkUploader(task);
    const sentIndices: number[] = [];
    u.uploadChunkImpl = async (info, reportLoaded) => {
      sentIndices.push(info.index);
      reportLoaded(info.chunk.size);
    };

    await u.run();

    expect(sentIndices).toEqual([0, 1]);
    expect(u.status).toBe(Status.finished);
  });

  it("keeps final chunk unacknowledged on lost response so subsequent resume completes it", async () => {
    const task1 = makeTask();
    const u1 = new TestChunkUploader(task1);
    u1.uploadChunkImpl = async (info, reportLoaded) => {
      reportLoaded(info.chunk.size); // all socket bytes transferred
      if (info.index === 1) {
        throw new HTTPError(new AxiosError("Network response lost"), "/file/upload/sess-1/1");
      }
    };
    let caught: Error | undefined;
    try {
      await u1.run();
    } catch (e) {
      caught = e as Error;
    }
    expect(caught).toBeInstanceOf(HTTPError);
    u1.triggerSetError(caught!);
    expect(deleteUploadSessionMock).not.toHaveBeenCalled();

    const cached = resumeCache.get("cloudreve://my/video.bin") as Task;
    expect(cached).toBeDefined();
    expect(cached.chunkProgress[0].acknowledged).toBe(true);
    expect(cached.chunkProgress[1].acknowledged).toBe(false);
    expect(cached.chunkProgress[1].loaded).toBe(0);

    // Resume retries only chunk 1 and finishes cleanly.
    const task2 = makeTask();
    const u2 = new TestChunkUploader(task2);
    const sentOnResume: number[] = [];
    u2.uploadChunkImpl = async (info, reportLoaded) => {
      sentOnResume.push(info.index);
      reportLoaded(info.chunk.size);
    };
    await u2.run();

    expect(sentOnResume).toEqual([1]);
    expect(u2.status).toBe(Status.finished);
    expect(resumeCache.size).toBe(0);
  });
});
