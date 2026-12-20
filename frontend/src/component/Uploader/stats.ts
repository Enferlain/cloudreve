import Base, { Status } from "./core/uploader/base.ts";

export type UploadPhase =
  | "idle"
  | "enumerating"
  | "preparing"
  | "transferring"
  | "finalizing"
  | "paused"
  | "completed"
  | "completed_with_errors";

export interface EnumerationState {
  active: boolean;
  files: number;
  bytes: number;
}

export interface ArchivedUploadStats {
  totalFiles: number;
  finishedFiles: number;
  canceledFiles: number;
  rapidUploadedFiles: number;
  totalSize: number;
  processedSize: number;
  succeededSize: number;
  rapidUploadedSize: number;
  resumedBaselineSize: number;
  networkBytes: number;
}

export interface UploadStats {
  totalFiles: number;
  finishedFiles: number;
  failedFiles: number;
  canceledFiles: number;
  resumableFiles: number;
  activeFiles: number;
  queuedFiles: number;
  preparingFiles: number;
  transferringFiles: number;
  finalizingFiles: number;
  rapidUploadedFiles: number;
  rapidUploadedSize: number;
  resumedBaselineSize: number;
  networkBytes: number;
  archivedFiles: number;
  totalSize: number;
  processedSize: number;
  succeededSize: number;
  percent: number;
  badgeCount: number;
  allFinished: boolean;
  batchSettled: boolean;
  phase: UploadPhase;
}

export const MAX_RETAINED_FINISHED_TASKS = 500;
export const COMPACTION_BATCH_SIZE = 200;

export function emptyArchivedStats(): ArchivedUploadStats {
  return {
    totalFiles: 0,
    finishedFiles: 0,
    canceledFiles: 0,
    rapidUploadedFiles: 0,
    totalSize: 0,
    processedSize: 0,
    succeededSize: 0,
    rapidUploadedSize: 0,
    resumedBaselineSize: 0,
    networkBytes: 0,
  };
}

function clampBytes(loaded: number, size: number): number {
  if (!Number.isFinite(loaded) || loaded <= 0) {
    return 0;
  }
  if (!Number.isFinite(size) || size <= 0) {
    return 0;
  }
  return Math.min(size, loaded);
}

function taskSize(u: Base): number {
  return Number.isFinite(u.task.size) && u.task.size > 0 ? u.task.size : 0;
}

function taskNetworkBytes(u: Base, effectiveLoaded: number, size: number): { baseline: number; network: number } {
  if (u.rapidUploaded) {
    return { baseline: 0, network: 0 };
  }
  const baseline = clampBytes(u.resumedBaselineBytes ?? 0, size);
  return {
    baseline,
    network: Math.max(0, effectiveLoaded - baseline),
  };
}

/**
 * Rolls a finished or canceled task into the scalar archived accumulator so
 * its Base/File references can be dropped for GC without losing exact totals.
 */
export function archiveTaskIntoStats(archived: ArchivedUploadStats, u: Base): boolean {
  if (u.status !== Status.finished && u.status !== Status.canceled) {
    return false;
  }
  const size = taskSize(u);
  archived.totalFiles += 1;
  if (u.status === Status.finished) {
    archived.finishedFiles += 1;
    archived.totalSize += size;
    archived.processedSize += size;
    archived.succeededSize += size;
    if (u.rapidUploaded) {
      archived.rapidUploadedFiles += 1;
      archived.rapidUploadedSize += size;
    } else {
      const { baseline, network } = taskNetworkBytes(u, size, size);
      archived.resumedBaselineSize += baseline;
      archived.networkBytes += network;
    }
  } else {
    archived.canceledFiles += 1;
    // Preserve any real network bytes already transferred before cancellation
    // so aggregate speed/ETA does not dip backwards on eviction.
    const loaded = clampBytes(u.progress?.total?.loaded ?? 0, size);
    const { baseline, network } = taskNetworkBytes(u, loaded, size);
    archived.resumedBaselineSize += baseline;
    archived.networkBytes += network;
  }
  return true;
}

/**
 * Evicts older finished/canceled tasks beyond `maxRetainedFinished` into
 * `archived`, always retaining active, failed, and interrupted (resumable)
 * tasks so users can inspect or retry unresolved work.
 *
 * Returns `null` when fewer than `minEvict` tasks would be evicted to avoid
 * needless React array allocations on every stats tick.
 */
export function compactUploaders(
  uploaders: ReadonlyArray<Base>,
  archived: ArchivedUploadStats,
  maxRetainedFinished = MAX_RETAINED_FINISHED_TASKS,
  minEvict = COMPACTION_BATCH_SIZE,
): Base[] | null {
  let evictableCount = 0;
  for (let i = 0; i < uploaders.length; i++) {
    const st = uploaders[i].status;
    if (st === Status.finished || st === Status.canceled) {
      evictableCount += 1;
    }
  }
  const toEvict = evictableCount - Math.max(0, maxRetainedFinished);
  if (toEvict <= 0 || toEvict < minEvict) {
    return null;
  }

  let evicted = 0;
  const retained: Base[] = [];
  retained.length = 0;
  for (let i = 0; i < uploaders.length; i++) {
    const u = uploaders[i];
    if (evicted < toEvict && (u.status === Status.finished || u.status === Status.canceled)) {
      archiveTaskIntoStats(archived, u);
      evicted += 1;
      continue;
    }
    retained.push(u);
  }
  return retained;
}

/**
 * Computes accurate aggregate file, byte, deduplication, and phase statistics
 * across retained upload tasks plus any compacted scalar archive.
 *
 * - Only Status.finished counts toward finishedFiles and succeededSize.
 * - Failed (Status.error) tasks contribute only actually transferred bytes,
 *   never their full task.size, so partial failures cannot report 100%.
 * - Canceled tasks are tracked in canceledFiles and excluded from byte totals.
 * - Deduplicated (rapid_uploaded) tasks contribute logical bytes to
 *   processedSize/succeededSize but zero bytes to networkBytes.
 * - badgeCount keeps active, failed, and interrupted (resumable) tasks visible.
 */
export function computeUploadStats(
  uploaders: ReadonlyArray<Base>,
  archived?: ArchivedUploadStats,
  enumeration?: EnumerationState,
): UploadStats {
  let totalFiles = archived?.totalFiles ?? 0;
  let finishedFiles = archived?.finishedFiles ?? 0;
  let failedFiles = 0;
  let canceledFiles = archived?.canceledFiles ?? 0;
  let resumableFiles = 0;
  let queuedFiles = 0;
  let preparingFiles = 0;
  let transferringFiles = 0;
  let finalizingFiles = 0;
  let rapidUploadedFiles = archived?.rapidUploadedFiles ?? 0;
  let rapidUploadedSize = archived?.rapidUploadedSize ?? 0;
  let resumedBaselineSize = archived?.resumedBaselineSize ?? 0;
  let networkBytes = archived?.networkBytes ?? 0;
  let totalSize = archived?.totalSize ?? 0;
  let processedSize = archived?.processedSize ?? 0;
  let succeededSize = archived?.succeededSize ?? 0;
  const archivedFiles = archived?.totalFiles ?? 0;

  for (let i = 0; i < uploaders.length; i++) {
    const u = uploaders[i];
    const size = taskSize(u);
    const loaded = clampBytes(u.progress?.total?.loaded ?? 0, size);

    totalFiles += 1;
    switch (u.status) {
      case Status.finished:
        finishedFiles += 1;
        totalSize += size;
        processedSize += size;
        succeededSize += size;
        if (u.rapidUploaded) {
          rapidUploadedFiles += 1;
          rapidUploadedSize += size;
        } else {
          const nb = taskNetworkBytes(u, size, size);
          resumedBaselineSize += nb.baseline;
          networkBytes += nb.network;
        }
        break;
      case Status.error: {
        failedFiles += 1;
        totalSize += size;
        processedSize += loaded;
        const nb = taskNetworkBytes(u, loaded, size);
        resumedBaselineSize += nb.baseline;
        networkBytes += nb.network;
        break;
      }
      case Status.canceled: {
        canceledFiles += 1;
        const nb = taskNetworkBytes(u, loaded, size);
        resumedBaselineSize += nb.baseline;
        networkBytes += nb.network;
        break;
      }
      case Status.resumable:
        resumableFiles += 1;
        totalSize += size;
        processedSize += loaded;
        break;
      case Status.added:
      case Status.initialized:
      case Status.queued:
        queuedFiles += 1;
        totalSize += size;
        processedSize += loaded;
        break;
      case Status.preparing:
        preparingFiles += 1;
        totalSize += size;
        processedSize += loaded;
        break;
      case Status.processing: {
        transferringFiles += 1;
        totalSize += size;
        processedSize += loaded;
        const nb = taskNetworkBytes(u, loaded, size);
        resumedBaselineSize += nb.baseline;
        networkBytes += nb.network;
        break;
      }
      case Status.finishing: {
        finalizingFiles += 1;
        totalSize += size;
        processedSize += loaded;
        const nb = taskNetworkBytes(u, loaded, size);
        resumedBaselineSize += nb.baseline;
        networkBytes += nb.network;
        break;
      }
      default:
        totalSize += size;
        processedSize += loaded;
        break;
    }
  }

  const activeFiles = queuedFiles + preparingFiles + transferringFiles + finalizingFiles;
  const nonCanceled = totalFiles - canceledFiles;
  const percent =
    totalSize === 0
      ? nonCanceled > 0
        ? Math.min(100, Math.max(0, (finishedFiles / nonCanceled) * 100))
        : 0
      : Math.min(100, Math.max(0, (processedSize / totalSize) * 100));

  const allFinished = nonCanceled > 0 && finishedFiles === nonCanceled;
  const batchSettled = !enumeration?.active && totalFiles > 0 && activeFiles === 0;

  let phase: UploadPhase = "idle";
  if (enumeration?.active) {
    phase = "enumerating";
  } else if (transferringFiles > 0) {
    phase = "transferring";
  } else if (finalizingFiles > 0) {
    phase = "finalizing";
  } else if (preparingFiles > 0 || queuedFiles > 0) {
    phase = "preparing";
  } else if (resumableFiles > 0) {
    phase = "paused";
  } else if (totalFiles > 0) {
    phase = failedFiles > 0 || canceledFiles > 0 || !allFinished ? "completed_with_errors" : "completed";
  }

  return {
    totalFiles,
    finishedFiles,
    failedFiles,
    canceledFiles,
    resumableFiles,
    activeFiles,
    queuedFiles,
    preparingFiles,
    transferringFiles,
    finalizingFiles,
    rapidUploadedFiles,
    rapidUploadedSize,
    resumedBaselineSize,
    networkBytes,
    archivedFiles,
    totalSize,
    processedSize,
    succeededSize,
    percent,
    badgeCount: activeFiles + failedFiles + resumableFiles,
    allFinished,
    batchSettled,
    phase,
  };
}

export interface SpeedSample {
  networkSpeed: number;
  averageSpeed: number;
  peakSpeed: number;
  etaSeconds: number | null;
  elapsedSeconds: number;
}

/**
 * Scalar-only network transfer speed & ETA tracker (O(1) memory, zero per-file
 * state). Only counts actual network bytes — deduplicated (rapid_uploaded) and
 * resumed baseline bytes never inflate speed or produce bogus ETAs.
 */
export class UploadSpeedTracker {
  private startMs: number | null = null;
  private endMs: number | null = null;
  private lastSampleMs: number | null = null;
  private lastNetworkBytes = 0;
  private smoothedSpeed = 0;
  private peakSpeed = 0;

  public reset(): void {
    this.startMs = null;
    this.endMs = null;
    this.lastSampleMs = null;
    this.lastNetworkBytes = 0;
    this.smoothedSpeed = 0;
    this.peakSpeed = 0;
  }

  public markStarted(nowMs: number): void {
    if (this.startMs === null) {
      this.startMs = nowMs;
      this.lastSampleMs = nowMs;
      this.endMs = null;
    }
  }

  public sample(
    nowMs: number,
    networkBytes: number,
    isTransferring: boolean,
    remainingLogicalBytes: number,
    isSettled = false,
  ): SpeedSample {
    const safeBytes = Number.isFinite(networkBytes) && networkBytes > 0 ? networkBytes : 0;

    if (this.startMs === null) {
      if (isTransferring || safeBytes > 0 || isSettled) {
        this.startMs = nowMs;
        this.lastSampleMs = nowMs;
        this.lastNetworkBytes = safeBytes;
        if (isSettled) {
          this.endMs = nowMs;
        }
      }
      return { networkSpeed: 0, averageSpeed: 0, peakSpeed: 0, etaSeconds: null, elapsedSeconds: 0 };
    }

    if (isSettled) {
      if (this.endMs === null) {
        this.endMs = nowMs;
      }
    } else {
      this.endMs = null;
    }

    const effectiveEndMs = this.endMs ?? nowMs;
    const elapsedSeconds = Math.max(0, (effectiveEndMs - this.startMs) / 1000);
    const averageSpeed =
      safeBytes > 0 && elapsedSeconds > 0
        ? Math.round(safeBytes / Math.max(0.05, elapsedSeconds))
        : 0;

    if (!isTransferring) {
      this.lastSampleMs = nowMs;
      this.lastNetworkBytes = Math.max(this.lastNetworkBytes, safeBytes);
      return {
        networkSpeed: 0,
        averageSpeed,
        peakSpeed: Math.round(this.peakSpeed),
        etaSeconds: null,
        elapsedSeconds,
      };
    }

    const dtSec = this.lastSampleMs !== null ? (nowMs - this.lastSampleMs) / 1000 : 0;
    if (dtSec >= 0.25) {
      const deltaBytes = safeBytes >= this.lastNetworkBytes ? safeBytes - this.lastNetworkBytes : 0;
      const instantSpeed = deltaBytes / dtSec;
      // Time-weighted EMA (~3s half-life) keeps speed/ETA steady on large batches.
      const alpha = 1 - Math.exp(-dtSec / 3);
      if (this.smoothedSpeed === 0) {
        this.smoothedSpeed = instantSpeed;
      } else {
        this.smoothedSpeed = alpha * instantSpeed + (1 - alpha) * this.smoothedSpeed;
      }
      if (this.smoothedSpeed > this.peakSpeed) {
        this.peakSpeed = this.smoothedSpeed;
      }
      this.lastSampleMs = nowMs;
      this.lastNetworkBytes = safeBytes;
    }

    // Require meaningful transferred network bytes before showing speed or ETA
    // so deduplicated/zero-byte bursts never fabricate fake estimates.
    if (safeBytes === 0 || this.smoothedSpeed < 1) {
      return {
        networkSpeed: 0,
        averageSpeed,
        peakSpeed: Math.round(this.peakSpeed),
        etaSeconds: null,
        elapsedSeconds,
      };
    }

    const etaSeconds =
      remainingLogicalBytes > 0 && Number.isFinite(remainingLogicalBytes)
        ? Math.ceil(remainingLogicalBytes / this.smoothedSpeed)
        : null;

    return {
      networkSpeed: Math.round(this.smoothedSpeed),
      averageSpeed,
      peakSpeed: Math.round(this.peakSpeed),
      etaSeconds,
      elapsedSeconds,
    };
  }
}
