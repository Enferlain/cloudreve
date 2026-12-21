import { describe, expect, it, vi } from "vitest";

vi.mock("../../i18n.ts", () => ({
  default: { t: (k: string) => k },
}));

vi.mock("./core/errors", () => ({
  ProcessingTaskDuplicatedError: class ProcessingTaskDuplicatedError extends Error {},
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

// BenchUploader uses lightweight mock file objects (without Blob.slice) to
// measure Pool scheduling overhead; stub store & sha256File here so the
// benchmark measures Pool rather than 90,000 hashing exceptions. Production
// Base.run() hashing remains unchanged.
vi.mock("../../redux/store.ts", () => ({
  store: {
    getState: () => ({
      siteConfig: { basic: { config: { upload_dedup: false } } },
    }),
  },
}));

vi.mock("./core/utils/helper.ts", async () => {
  const actual = await vi.importActual<typeof import("./core/utils/helper.ts")>("./core/utils/helper.ts");
  return {
    ...actual,
    sha256File: vi.fn().mockResolvedValue("0".repeat(64)),
  };
});

import { PolicyType, StoragePolicy } from "../../api/explorer.ts";
import Logger from "./core/logger.ts";
import type UploadManager from "./core";
import { TaskType } from "./core/types.ts";
import Base, { Status } from "./core/uploader/base.ts";
import { getAllFileEntries } from "./core/utils/helper.ts";
import { Pool } from "./core/utils/pool.ts";
import {
  compactUploaders,
  computeUploadStats,
  emptyArchivedStats,
  MAX_RETAINED_FINISHED_TASKS,
  UploadSpeedTracker,
} from "./stats.ts";

const testPolicy: StoragePolicy = {
  id: "1",
  name: "local",
  type: PolicyType.local,
  max_size: 0,
};

const sharedManager = {
  logger: new Logger("ERROR", "TEST"),
  pool: {
    enqueue: () => Promise.resolve(),
  },
} as unknown as UploadManager;

class BenchUploader extends Base {
  public uploadImpl: () => Promise<unknown> = async () => {};

  public upload(): Promise<unknown> {
    return this.uploadImpl();
  }

  public setState(status: Status, loaded?: number, rapid = false, resumedBaseline = 0) {
    this.status = status;
    this.rapidUploaded = rapid;
    this.resumedBaselineBytes = resumedBaseline;
    if (loaded !== undefined) {
      this.progress = { total: this.getProgressInfoItem(loaded, this.task.size) };
    }
  }
}

function makeBenchUploader(
  name: string,
  size: number,
  status = Status.queued,
  loaded?: number,
  rapid = false,
  resumedBaseline = 0,
): BenchUploader {
  const file = { name, size, type: "audio/flac", lastModified: 0 } as unknown as File;
  const u = new BenchUploader(
    {
      type: TaskType.file,
      policy: testPolicy,
      dst: "cloudreve://my/",
      file,
      blob: file,
      size,
      name,
      chunkProgress: [],
      resumed: resumedBaseline > 0,
    },
    sharedManager,
  );
  u.setState(status, loaded, rapid, resumedBaseline);
  return u;
}

describe("upload phases, deduplication, speed & ETA", () => {
  it("distinguishes enumerating, preparing, transferring, finalizing, paused, completed, and completed_with_errors", () => {
    expect(computeUploadStats([]).phase).toBe("idle");
    expect(computeUploadStats([], undefined, { active: true, files: 12, bytes: 4096 }).phase).toBe("enumerating");

    const queued = makeBenchUploader("q.flac", 100, Status.queued, 0);
    expect(computeUploadStats([queued]).phase).toBe("preparing");

    const preparing = makeBenchUploader("p.flac", 100, Status.preparing, 0);
    expect(computeUploadStats([preparing]).phase).toBe("preparing");

    const transferring = makeBenchUploader("t.flac", 100, Status.processing, 50);
    const finalizing = makeBenchUploader("f.flac", 100, Status.finishing, 100);
    expect(computeUploadStats([transferring, finalizing]).phase).toBe("transferring");
    expect(computeUploadStats([finalizing]).phase).toBe("finalizing");
    expect(computeUploadStats([finalizing]).batchSettled).toBe(false);

    const paused = makeBenchUploader("r.flac", 100, Status.resumable, 40);
    expect(computeUploadStats([paused]).phase).toBe("paused");
    expect(computeUploadStats([paused]).batchSettled).toBe(true);

    const done = makeBenchUploader("ok.flac", 100, Status.finished, 100);
    const doneStats = computeUploadStats([done]);
    expect(doneStats.phase).toBe("completed");
    expect(doneStats.batchSettled).toBe(true);
    expect(doneStats.allFinished).toBe(true);

    const failed = makeBenchUploader("bad.flac", 100, Status.error, 20);
    const errStats = computeUploadStats([done, failed]);
    expect(errStats.phase).toBe("completed_with_errors");
    expect(errStats.batchSettled).toBe(true);
    expect(errStats.allFinished).toBe(false);

    const canceled = makeBenchUploader("cancel.flac", 100, Status.canceled, 10);
    const canceledStats = computeUploadStats([done, canceled]);
    expect(canceledStats.phase).toBe("completed_with_errors");
    expect(canceledStats.canceledFiles).toBe(1);
    expect(canceledStats.batchSettled).toBe(true);
  });

  it("excludes deduplicated (rapid_uploaded) and resumed baseline bytes from network speed & ETA", () => {
    const dedup = makeBenchUploader("dup.flac", 10_000_000, Status.finished, 10_000_000, true);
    const statsAllDedup = computeUploadStats([dedup]);
    expect(statsAllDedup.processedSize).toBe(10_000_000);
    expect(statsAllDedup.succeededSize).toBe(10_000_000);
    expect(statsAllDedup.rapidUploadedFiles).toBe(1);
    expect(statsAllDedup.rapidUploadedSize).toBe(10_000_000);
    expect(statsAllDedup.networkBytes).toBe(0);

    const tracker = new UploadSpeedTracker();
    expect(tracker.sample(0, 0, true, 10_000_000)).toEqual({
      networkSpeed: 0,
      averageSpeed: 0,
      peakSpeed: 0,
      etaSeconds: null,
      elapsedSeconds: 0,
    });
    expect(tracker.sample(2000, statsAllDedup.networkBytes, true, 5_000_000)).toEqual({
      networkSpeed: 0,
      averageSpeed: 0,
      peakSpeed: 0,
      etaSeconds: null,
      elapsedSeconds: 2,
    });

    // Mixed: 1 dedup (10 MB) + 1 resumed (4 MB baseline, 6 MB loaded => 2 MB network).
    const resumed = makeBenchUploader("res.flac", 10_000_000, Status.processing, 6_000_000, false, 4_000_000);
    const mixed = computeUploadStats([dedup, resumed]);
    expect(mixed.processedSize).toBe(16_000_000);
    expect(mixed.resumedBaselineSize).toBe(4_000_000);
    expect(mixed.networkBytes).toBe(2_000_000);

    tracker.reset();
    tracker.sample(1000, 0, true, 10_000_000);
    const s = tracker.sample(2000, 2_000_000, true, 4_000_000);
    expect(s.networkSpeed).toBe(2_000_000);
    expect(s.averageSpeed).toBe(2_000_000);
    expect(s.peakSpeed).toBe(2_000_000);
    expect(s.etaSeconds).toBe(2);

    // ETA & speed suppressed when finalizing/paused, while elapsed freezes on settled.
    const settled = tracker.sample(3000, 2_000_000, false, 0, true);
    expect(settled.etaSeconds).toBeNull();
    expect(settled.networkSpeed).toBe(0);
    expect(settled.elapsedSeconds).toBe(2);
    expect(settled.peakSpeed).toBe(2_000_000);
    expect(tracker.sample(9000, 2_000_000, false, 0, true).elapsedSeconds).toBe(2);

    // Fast sub-second batch that completes between 1s ticks still reports average speed.
    tracker.reset();
    tracker.markStarted(1000);
    const fastSettled = tracker.sample(1250, 2_000_000, false, 0, true);
    expect(fastSettled.elapsedSeconds).toBeCloseTo(0.25);
    expect(fastSettled.averageSpeed).toBe(8_000_000);
  });

  it("compacts finished and canceled tasks while preserving exact aggregate totals and unresolved tasks", () => {
    const archived = emptyArchivedStats();
    const list: BenchUploader[] = [];
    for (let i = 0; i < 800; i++) {
      list.push(makeBenchUploader(`ok-${i}.mp3`, 1000, Status.finished, 1000, i % 4 === 0));
    }
    list.push(makeBenchUploader("fail.mp3", 2000, Status.error, 500));
    list.push(makeBenchUploader("resume.mp3", 3000, Status.resumable, 1000));
    list.push(makeBenchUploader("active.mp3", 4000, Status.processing, 2000));
    list.push(makeBenchUploader("cancel.mp3", 5000, Status.canceled, 700));

    const before = computeUploadStats(list, archived);
    const retained = compactUploaders(list, archived, MAX_RETAINED_FINISHED_TASKS, 100);
    expect(retained).not.toBeNull();
    expect(retained!.length).toBe(MAX_RETAINED_FINISHED_TASKS + 3); // +1 error, +1 resumable, +1 processing

    const after = computeUploadStats(retained!, archived);
    expect(after.totalFiles).toBe(before.totalFiles);
    expect(after.finishedFiles).toBe(before.finishedFiles);
    expect(after.failedFiles).toBe(before.failedFiles);
    expect(after.canceledFiles).toBe(before.canceledFiles);
    expect(after.resumableFiles).toBe(before.resumableFiles);
    expect(after.activeFiles).toBe(before.activeFiles);
    expect(after.totalSize).toBe(before.totalSize);
    expect(after.processedSize).toBe(before.processedSize);
    expect(after.succeededSize).toBe(before.succeededSize);
    expect(after.rapidUploadedFiles).toBe(before.rapidUploadedFiles);
    expect(after.rapidUploadedSize).toBe(before.rapidUploadedSize);
    expect(after.networkBytes).toBe(before.networkBytes);
    expect(after.phase).toBe(before.phase);
    expect(after.archivedFiles).toBe(301);
  });
});

describe("90k–300k scale & responsiveness", () => {
  it("runs FIFO Pool in O(1) amortized time across 90,000 tasks", async () => {
    let emptyCalls = 0;
    const pool = new Pool(16, () => {
      emptyCalls += 1;
    });
    const total = 90_000;
    const tasks: BenchUploader[] = new Array(total);
    for (let i = 0; i < total; i++) {
      tasks[i] = makeBenchUploader(`f-${i}.mp3`, 1024, Status.queued, 0);
    }

    const t0 = performance.now();
    const promises: Promise<void>[] = new Array(total);
    for (let i = 0; i < total; i++) {
      promises[i] = pool.enqueue(tasks[i]);
    }
    await Promise.all(promises);
    const elapsedMs = performance.now() - t0;

    expect(pool.pendingCount).toBe(0);
    expect(pool.processing.length).toBe(0);
    expect(emptyCalls).toBe(1);
    expect(elapsedMs).toBeLessThan(5000);
    console.info(`[scale] Pool 90k tasks: ${elapsedMs.toFixed(1)} ms`);
  });

  it("aggregates and compacts 300,000 tasks with bounded retained memory and exact totals", () => {
    const total = 300_000;
    const archived = emptyArchivedStats();
    let retained: Base[] = [];
    const expectedSize = 1024;
    let expectedFinished = 0;
    let expectedFailed = 0;
    let expectedDedup = 0;
    let expectedNetwork = 0;
    let aggMs = 0;

    const batchSize = 5_000;
    for (let offset = 0; offset < total; offset += batchSize) {
      for (let i = offset; i < offset + batchSize; i++) {
        const isFailed = i % 1000 === 0 && i > 0;
        const isDedup = !isFailed && i % 3 === 0;
        if (isFailed) {
          expectedFailed += 1;
          expectedNetwork += 256;
          retained.push(makeBenchUploader(`f-${i}.flac`, expectedSize, Status.error, 256));
        } else {
          expectedFinished += 1;
          if (isDedup) {
            expectedDedup += 1;
          } else {
            expectedNetwork += expectedSize;
          }
          retained.push(makeBenchUploader(`f-${i}.flac`, expectedSize, Status.finished, expectedSize, isDedup));
        }
      }
      const tStart = performance.now();
      const next = compactUploaders(retained, archived, MAX_RETAINED_FINISHED_TASKS, 200);
      if (next !== null) {
        retained = next;
      }
      computeUploadStats(retained, archived);
      aggMs += performance.now() - tStart;
    }
    const finalStats = computeUploadStats(retained, archived);
    const maybeGc = (globalThis as { gc?: () => void }).gc;
    maybeGc?.();
    const heapMB = process.memoryUsage().heapUsed / (1024 * 1024);

    expect(finalStats.totalFiles).toBe(total);
    expect(finalStats.finishedFiles).toBe(expectedFinished);
    expect(finalStats.failedFiles).toBe(expectedFailed);
    expect(finalStats.rapidUploadedFiles).toBe(expectedDedup);
    expect(finalStats.networkBytes).toBe(expectedNetwork);
    expect(finalStats.batchSettled).toBe(true);
    expect(finalStats.phase).toBe("completed_with_errors");
    expect(retained.length).toBe(MAX_RETAINED_FINISHED_TASKS + expectedFailed);
    expect(aggMs).toBeLessThan(1000);
    console.info(
      `[scale] 300k compact+aggregate (60 passes): ${aggMs.toFixed(1)} ms, retained=${retained.length}, archived=${finalStats.archivedFiles}, heap=${heapMB.toFixed(1)} MiB`,
    );
  });

  it("does not run or create a session for tasks canceled while queued", async () => {
    let uploaded = false;
    const u = makeBenchUploader("queued-cancel.flac", 4096, Status.queued, 0);
    u.uploadImpl = async () => {
      uploaded = true;
    };
    await u.cancel();
    expect(u.status).toBe(Status.canceled);
    await u.run();
    expect(u.status).toBe(Status.canceled);
    expect(uploaded).toBe(false);
  });

  it("rejects thousands of consecutive duplicate tasks iteratively without stack overflow", async () => {
    const pool = new Pool(2);
    let resolveBlocker!: () => void;
    const blocker = makeBenchUploader("dup.flac", 1024, Status.queued, 0);
    blocker.run = () =>
      new Promise<void>((resolve) => {
        resolveBlocker = resolve;
      });
    const blockerPromise = pool.enqueue(blocker);

    const dupPromises: Promise<void>[] = [];
    for (let i = 0; i < 5_000; i++) {
      dupPromises.push(pool.enqueue(makeBenchUploader("dup.flac", 1024, Status.queued, 0)));
    }
    const results = await Promise.allSettled(dupPromises);
    expect(results.every((r) => r.status === "rejected")).toBe(true);

    resolveBlocker();
    await blockerPromise;
    expect(pool.pendingCount).toBe(0);
    expect(pool.processing.length).toBe(0);
  });

  it("enumerates a large nested directory tree without O(n^2) queue shifts and reports progress", async () => {
    const folders = 100;
    const filesPerFolder = 100; // 10,000 files total across nested directories
    const mkFileEntry = (path: string, size: number) => ({
      isFile: true,
      isDirectory: false,
      fullPath: path,
      file: (cb: (f: File) => void) => {
        const f = new File([new Uint8Array(0)], path.split("/").pop() ?? "f");
        Object.defineProperty(f, "size", { value: size });
        cb(f);
      },
    });
    const mkDirEntry = (name: string, children: unknown[]) => ({
      isFile: false,
      isDirectory: true,
      fullPath: `/${name}`,
      createReader: () => {
        let idx = 0;
        return {
          readEntries: (cb: (entries: unknown[]) => void) => {
            if (idx >= children.length) {
              cb([]);
              return;
            }
            const slice = children.slice(idx, idx + 100);
            idx += 100;
            cb(slice);
          },
        };
      },
    });

    const subDirs = Array.from({ length: folders }, (_, d) =>
      mkDirEntry(
        `album-${d}`,
        Array.from({ length: filesPerFolder }, (_, f) => mkFileEntry(`/root/album-${d}/track-${f}.flac`, 100)),
      ),
    );
    const rootEntry = mkDirEntry("root", subDirs);
    const fakeList = {
      length: 1,
      0: {
        webkitGetAsEntry: () => rootEntry,
        getAsFile: () => null,
      },
    } as unknown as DataTransferItemList;

    let lastFiles = 0;
    let lastBytes = 0;
    let progressEvents = 0;
    const t0 = performance.now();
    const files = await getAllFileEntries(fakeList, (count, bytes) => {
      progressEvents += 1;
      lastFiles = count;
      lastBytes = bytes;
    });
    const elapsedMs = performance.now() - t0;

    expect(files.length).toBe(folders * filesPerFolder);
    expect(lastFiles).toBe(folders * filesPerFolder);
    expect(lastBytes).toBe(folders * filesPerFolder * 100);
    expect(progressEvents).toBeGreaterThanOrEqual(2);
    console.info(`[scale] enumerate 10k nested files: ${elapsedMs.toFixed(1)} ms, progressEvents=${progressEvents}`);
  });
});
