import { describe, expect, it, vi } from "vitest";

vi.mock("../../i18n.ts", () => ({
  default: { t: (k: string) => k },
}));

vi.mock("./core/errors", () => ({
  UploaderError: class UploaderError extends Error {
    public Retryable() {
      return false;
    }
  },
}));

vi.mock("./core/api", () => ({
  createUploadSession: vi.fn(),
  deleteUploadSession: vi.fn().mockResolvedValue(undefined),
}));

import { PolicyType, StoragePolicy, UploadCredential } from "../../api/explorer.ts";
import { computeUploadStats } from "./stats.ts";
import Base, { Status, uploadPromisePool } from "./core/uploader/base.ts";
import { TaskType } from "./core/types.ts";
import Logger from "./core/logger.ts";
import type UploadManager from "./core";

const testPolicy: StoragePolicy = {
  id: "1",
  name: "local",
  type: PolicyType.local,
  max_size: 0,
};

function makeFakeManager(): UploadManager {
  return {
    logger: new Logger("ERROR", "TEST"),
    pool: {
      enqueue: vi.fn().mockResolvedValue(undefined),
    },
  } as unknown as UploadManager;
}

class FakeUploader extends Base {
  public uploadImpl: () => Promise<unknown> = async () => {};
  public afterUploadImpl: () => Promise<unknown> = async () => {};

  public upload(): Promise<unknown> {
    return this.uploadImpl();
  }

  protected override async afterUpload(): Promise<unknown> {
    return this.afterUploadImpl();
  }

  public setState(status: Status, loaded?: number) {
    this.status = status;
    if (loaded !== undefined) {
      this.progress = { total: this.getProgressInfoItem(loaded, this.task.size) };
    }
  }

  public fail(err: Error) {
    this.setError(err);
  }
}

function makeUploader(name: string, size: number, status = Status.queued, loaded?: number): FakeUploader {
  const file = new File([new Uint8Array(0)], name);
  Object.defineProperty(file, "size", { value: size });
  const u = new FakeUploader(
    {
      type: TaskType.file,
      policy: testPolicy,
      dst: "cloudreve://my/",
      file,
      blob: file,
      size,
      name,
      chunkProgress: [],
      resumed: false,
    },
    makeFakeManager(),
  );
  u.setState(status, loaded);
  return u;
}

describe("computeUploadStats", () => {
  it("excludes failed bytes inflation and reports partial failures accurately", () => {
    const ok = makeUploader("ok.flac", 1000, Status.finished, 1000);
    const failed = makeUploader("fail.flac", 1000, Status.error, 250);
    const stats = computeUploadStats([ok, failed]);

    expect(stats.totalFiles).toBe(2);
    expect(stats.finishedFiles).toBe(1);
    expect(stats.failedFiles).toBe(1);
    expect(stats.totalSize).toBe(2000);
    expect(stats.processedSize).toBe(1250);
    expect(stats.succeededSize).toBe(1000);
    expect(stats.percent).toBeCloseTo(62.5);
    expect(stats.allFinished).toBe(false);
    expect(stats.badgeCount).toBe(1);
  });

  it("tracks interrupted (resumable) and canceled uploads without claiming completion", () => {
    const ok = makeUploader("a.mp3", 500, Status.finished, 500);
    const interrupted = makeUploader("b.mp3", 500, Status.resumable, 200);
    const canceled = makeUploader("c.mp3", 900, Status.canceled, 100);

    const stats = computeUploadStats([ok, interrupted, canceled]);
    expect(stats.totalFiles).toBe(3);
    expect(stats.finishedFiles).toBe(1);
    expect(stats.resumableFiles).toBe(1);
    expect(stats.canceledFiles).toBe(1);
    expect(stats.totalSize).toBe(1000);
    expect(stats.processedSize).toBe(700);
    expect(stats.succeededSize).toBe(500);
    expect(stats.allFinished).toBe(false);
    expect(stats.badgeCount).toBe(1);
  });

  it("handles 0-byte files and rapid uploads with no progress object", () => {
    const empty = makeUploader("empty.txt", 0, Status.finished);
    const rapid = makeUploader("rapid.flac", 4096, Status.finished);
    const stats = computeUploadStats([empty, rapid]);

    expect(stats.percent).toBe(100);
    expect(Number.isNaN(stats.percent)).toBe(false);
    expect(stats.succeededSize).toBe(4096);
    expect(stats.allFinished).toBe(true);
    expect(stats.badgeCount).toBe(0);
    expect(empty.getProgressInfoItem(0, 0).percent).toBe(100);

    // Partial zero-byte batch must reflect file completion fraction (not 0%).
    const emptyDone = makeUploader("a.txt", 0, Status.finished);
    const emptyFailed = makeUploader("b.txt", 0, Status.error);
    const partialEmpty = computeUploadStats([emptyDone, emptyFailed]);
    expect(partialEmpty.percent).toBeCloseTo(50);
    expect(partialEmpty.allFinished).toBe(false);
    expect(partialEmpty.phase).toBe("completed_with_errors");
  });

  it("accurately aggregates large directory uploads (1,000 mixed files)", () => {
    const list: FakeUploader[] = [];
    let expectedTotal = 0;
    let expectedProcessed = 0;
    let expectedSucceeded = 0;
    let expectedFinished = 0;
    let expectedFailed = 0;
    let expectedActive = 0;

    for (let i = 0; i < 1000; i++) {
      const size = (i + 1) * 1024;
      if (i < 700) {
        list.push(makeUploader(`f-${i}.flac`, size, Status.finished, size));
        expectedTotal += size;
        expectedProcessed += size;
        expectedSucceeded += size;
        expectedFinished++;
      } else if (i < 850) {
        const loaded = Math.floor(size / 2);
        list.push(makeUploader(`f-${i}.flac`, size, Status.processing, loaded));
        expectedTotal += size;
        expectedProcessed += loaded;
        expectedActive++;
      } else if (i < 950) {
        const loaded = Math.floor(size / 4);
        list.push(makeUploader(`f-${i}.flac`, size, Status.error, loaded));
        expectedTotal += size;
        expectedProcessed += loaded;
        expectedFailed++;
      } else {
        list.push(makeUploader(`f-${i}.flac`, size, Status.canceled, 0));
      }
    }

    const stats = computeUploadStats(list);
    expect(stats.totalFiles).toBe(1000);
    expect(stats.finishedFiles).toBe(expectedFinished);
    expect(stats.activeFiles).toBe(expectedActive);
    expect(stats.failedFiles).toBe(expectedFailed);
    expect(stats.canceledFiles).toBe(50);
    expect(stats.totalSize).toBe(expectedTotal);
    expect(stats.processedSize).toBe(expectedProcessed);
    expect(stats.succeededSize).toBe(expectedSucceeded);
    expect(stats.allFinished).toBe(false);
    expect(stats.badgeCount).toBe(expectedActive + expectedFailed);
  });

  it("rejects uploadPromisePool entry on error instead of hanging", async () => {
    const u = makeUploader("broken.flac", 1024, Status.processing, 100);
    u.promiseId = "test-promise-err";
    const p = new Promise((resolve, reject) => {
      uploadPromisePool[u.promiseId!] = { resolve, reject };
    });

    u.fail(new Error("finalization failed"));
    await expect(p).rejects.toThrow("finalization failed");
    expect(u.status).toBe(Status.error);
    expect(uploadPromisePool["test-promise-err"]).toBeUndefined();
  });

  it("does not emit Status.finished when afterUpload finalization fails", async () => {
    const u = makeUploader("finalize-fail.flac", 2048, Status.queued);
    u.task.session = {
      session_id: "s-1",
      uri: "cloudreve://my/finalize-fail.flac",
      expires: Math.floor(Date.now() / 1000) + 3600,
      chunk_size: 2048,
      storage_policy: testPolicy,
    } as UploadCredential;
    const transitions: Status[] = [];
    u.subscribe({
      onTransition: (s) => transitions.push(s),
      onError: () => {},
      onProgress: () => {},
      onMsg: () => {},
    });
    // Force resume path so run() skips createUploadSession & redux store import.
    localStorage.setItem(
      u.key(),
      JSON.stringify({
        ...u.task,
        chunkProgress: [{ index: 0, loaded: 2048 }],
      }),
    );
    u.uploadImpl = async () => {};
    u.afterUploadImpl = async () => {
      throw new Error("server finalization failed");
    };

    await expect(u.run()).rejects.toThrow("server finalization failed");
    expect(transitions).not.toContain(Status.finished);
    localStorage.removeItem(u.key());
  });

  it("handles empty list, all-canceled, non-finite sizes, and loaded > size clamping", () => {
    const empty = computeUploadStats([]);
    expect(empty.totalFiles).toBe(0);
    expect(empty.percent).toBe(0);
    expect(empty.allFinished).toBe(false);
    expect(empty.badgeCount).toBe(0);

    const onlyCanceled = computeUploadStats([makeUploader("x.flac", 100, Status.canceled, 50)]);
    expect(onlyCanceled.canceledFiles).toBe(1);
    expect(onlyCanceled.totalSize).toBe(0);
    expect(onlyCanceled.percent).toBe(0);
    expect(onlyCanceled.allFinished).toBe(false);

    const clamped = makeUploader("over.flac", 100, Status.processing, 250);
    const badSize = makeUploader("nan.flac", Number.NaN, Status.processing, 100);
    const negSize = makeUploader("neg.flac", -50, Status.processing, 10);
    const res = computeUploadStats([clamped, badSize, negSize]);
    expect(res.totalSize).toBe(100);
    expect(res.processedSize).toBe(100);
    expect(res.percent).toBe(100);
    expect(res.allFinished).toBe(false);
  });
});
