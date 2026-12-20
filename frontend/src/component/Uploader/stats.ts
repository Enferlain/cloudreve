import Base, { Status } from "./core/uploader/base.ts";

export interface UploadStats {
  totalFiles: number;
  finishedFiles: number;
  failedFiles: number;
  canceledFiles: number;
  resumableFiles: number;
  activeFiles: number;
  totalSize: number;
  processedSize: number;
  succeededSize: number;
  percent: number;
  badgeCount: number;
  allFinished: boolean;
}

const activeStatuses = new Set<Status>([
  Status.added,
  Status.initialized,
  Status.queued,
  Status.preparing,
  Status.processing,
  Status.finishing,
]);

function clampBytes(loaded: number, size: number): number {
  if (!Number.isFinite(loaded) || loaded <= 0) {
    return 0;
  }
  if (!Number.isFinite(size) || size <= 0) {
    return 0;
  }
  return Math.min(size, loaded);
}

/**
 * Computes accurate aggregate file and byte statistics across upload tasks.
 *
 * - Only Status.finished counts toward finishedFiles and succeededSize.
 * - Failed (Status.error) tasks contribute only actually transferred bytes,
 *   never their full task.size, so partial failures cannot report 100%.
 * - Canceled tasks are tracked in canceledFiles and excluded from byte totals.
 * - badgeCount keeps active, failed, and interrupted (resumable) tasks visible.
 */
export function computeUploadStats(uploaders: ReadonlyArray<Base>): UploadStats {
  let totalFiles = 0;
  let finishedFiles = 0;
  let failedFiles = 0;
  let canceledFiles = 0;
  let resumableFiles = 0;
  let activeFiles = 0;
  let totalSize = 0;
  let processedSize = 0;
  let succeededSize = 0;

  for (const u of uploaders) {
    const size = Number.isFinite(u.task.size) && u.task.size > 0 ? u.task.size : 0;
    const loaded = clampBytes(u.progress?.total?.loaded ?? 0, size);

    totalFiles += 1;
    switch (u.status) {
      case Status.finished:
        finishedFiles += 1;
        totalSize += size;
        processedSize += size;
        succeededSize += size;
        break;
      case Status.error:
        failedFiles += 1;
        totalSize += size;
        processedSize += loaded;
        break;
      case Status.canceled:
        canceledFiles += 1;
        break;
      case Status.resumable:
        resumableFiles += 1;
        totalSize += size;
        processedSize += loaded;
        break;
      default:
        if (activeStatuses.has(u.status)) {
          activeFiles += 1;
        }
        totalSize += size;
        processedSize += loaded;
        break;
    }
  }

  const nonCanceled = totalFiles - canceledFiles;
  const percent =
    totalSize === 0
      ? nonCanceled > 0 && finishedFiles === nonCanceled
        ? 100
        : 0
      : Math.min(100, Math.max(0, (processedSize / totalSize) * 100));

  return {
    totalFiles,
    finishedFiles,
    failedFiles,
    canceledFiles,
    resumableFiles,
    activeFiles,
    totalSize,
    processedSize,
    succeededSize,
    percent,
    badgeCount: activeFiles + failedFiles + resumableFiles,
    allFinished: nonCanceled > 0 && finishedFiles === nonCanceled,
  };
}
