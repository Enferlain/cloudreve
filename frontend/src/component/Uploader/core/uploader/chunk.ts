import { CanceledError } from "axios";
import { APIError } from "../errors";
import * as utils from "../utils";
import Base from "./base";
import { EncryptedBlob } from "./encrypt/blob";

export interface ChunkProgress {
  loaded: number;
  index: number;
  etag?: string;
  // True only after the server returned HTTP 200 OK for this chunk.
  // Transferred socket bytes (loaded) alone must never allow skipping a chunk
  // on resume because finalization or DB commit may not have been confirmed.
  acknowledged?: boolean;
}

export interface ChunkInfo {
  chunk: Blob;
  index: number;
}

export default abstract class Chunk extends Base {
  protected chunks: Blob[] = [];
  private readonly DEFAULT_CONCURRENCY = 1; // Default concurrent uploads
  private readonly MAX_RETRIES = 3;
  private readonly MAX_FINALIZATION_RETRIES = 10;
  protected retryBaseDelayMs = 1000;
  protected finalizationRetryCapMs = 15000;
  private progressUpdateMutex = Promise.resolve(); // Ensure progress updates are serialized

  public upload = async () => {
    this.logger.info("Preparing uploading file chunks.");
    this.initBeforeUploadChunks();

    this.logger.info("Starting concurrent uploading of file chunks:", this.chunks);
    this.updateLocalCache();

    await this.uploadChunksWithDynamicPool();
  };

  private async uploadChunksWithDynamicPool() {
    // Only skip chunks that the server explicitly acknowledged. A chunk whose
    // bytes reached the socket (prog.loaded === chunk.size) without an ACK
    // (e.g. lost final response, 40073 finalization conflict, or 500) must be
    // re-sent on resume so completion is never silently skipped.
    const chunksToUpload = this.chunks
      .map((chunk, index) => ({ chunk, index }))
      .filter(({ chunk, index }) => {
        const prog = this.task.chunkProgress[index];
        return !prog || !prog.acknowledged || prog.loaded < chunk.size || chunk.size === 0;
      });

    if (chunksToUpload.length === 0) {
      this.logger.info("All chunks already acknowledged by server, skipping.");
      return;
    }

    this.logger.info(`Found ${chunksToUpload.length} chunks to upload out of ${this.chunks.length} total chunks.`);

    const concurrency = this.getConcurrency();
    let chunkIndex = 0;
    let activeCount = 0;
    let hasError = false;
    let firstError: unknown = null;

    // Helper function to start a new upload with immediate callback
    const startUpload = (chunkInfo: { chunk: Blob; index: number }): Promise<void> => {
      // Don't start new uploads if there's already an error
      if (hasError) {
        return Promise.resolve();
      }

      activeCount++;
      this.logger.info(`Starting chunk [${chunkInfo.index}], active uploads: ${activeCount}`);

      return this.uploadChunkWithRetryAndCallback(chunkInfo, () => {
        this.updateLocalCache();
      })
        .then(() => {
          activeCount--;
          this.logger.info(`Chunk [${chunkInfo.index}] completed successfully, active uploads: ${activeCount}`);

          // Start next chunk immediately if available and no error occurred
          if (!hasError && chunkIndex < chunksToUpload.length) {
            startUpload(chunksToUpload[chunkIndex++]);
          }
        })
        .catch((error) => {
          activeCount--;
          this.logger.error(`Chunk [${chunkInfo.index}] failed, stopping all uploads:`, error);

          // Mark error state to stop new uploads
          hasError = true;
          if (!firstError) {
            firstError = error;
          }

          // Cancel all remaining sibling uploads
          this.cancelToken.cancel();
        });
    };

    // Start initial uploads up to concurrency limit
    const initialPromises: Promise<void>[] = [];
    while (chunkIndex < chunksToUpload.length && initialPromises.length < concurrency) {
      initialPromises.push(startUpload(chunksToUpload[chunkIndex++]));
    }

    // Wait for all uploads to complete or fail
    await Promise.allSettled(initialPromises);

    // Wait for any remaining uploads started by callbacks to finish
    while (activeCount > 0) {
      await new Promise((resolve) => setTimeout(resolve, 100)); // Small delay to check active count
    }

    // Throw error immediately if any chunk failed
    if (firstError) {
      this.logger.error("Upload process stopped due to chunk failure");
      throw firstError;
    }

    this.logger.info("All chunks uploaded successfully.");
  }

  private getRetryPolicy(error: unknown): { maxRetries: number; capMs: number } | null {
    if (error instanceof APIError) {
      if (error.IsFinalizationConflict()) {
        return {
          maxRetries: this.MAX_FINALIZATION_RETRIES,
          capMs: this.finalizationRetryCapMs,
        };
      }
      if (!error.Retryable()) {
        // Permanent integrity, validation, quota, auth, or expired-session
        // errors must fail immediately instead of retrying indefinitely.
        return null;
      }
      return { maxRetries: this.MAX_RETRIES, capMs: this.finalizationRetryCapMs };
    }
    // Preserve automatic transient retries for third-party object-storage
    // chunk errors and generic/network errors.
    return { maxRetries: this.MAX_RETRIES, capMs: this.finalizationRetryCapMs };
  }

  private async uploadChunkWithRetryAndCallback(
    chunkInfo: ChunkInfo,
    onComplete: () => void,
    retryCount = 0,
  ): Promise<void> {
    // Check for cancellation before attempting upload
    if (this.cancelToken.token.reason) {
      throw new CanceledError("Upload cancelled by user");
    }

    try {
      if (chunkInfo.chunk instanceof EncryptedBlob && !this.task.policy.streaming_encryption) {
        chunkInfo.chunk = new Blob([await chunkInfo.chunk.bytes()]);
      }
      await this.uploadChunk(chunkInfo);
      // Record server acknowledgement only after uploadChunk resolves (HTTP 200),
      // serialized before persisting the resume cache.
      await this.markChunkAcknowledged(chunkInfo.index, chunkInfo.chunk.size);
      this.logger.info(`Chunk [${chunkInfo.index}] acknowledged by server.`);
      onComplete();
    } catch (error) {
      // Don't retry if upload was cancelled
      if (this.cancelToken.token.reason || error instanceof CanceledError) {
        throw error;
      }

      // A chunk request failed after socket bytes may already have been sent;
      // ensure it stays unacknowledged in the persisted resume cache.
      await this.markChunkUnacknowledged(chunkInfo.index);
      this.updateLocalCache();

      const policy = this.getRetryPolicy(error);
      if (policy && retryCount < policy.maxRetries) {
        this.logger.warn(
          `Chunk [${chunkInfo.index}] upload failed, retrying (${retryCount + 1}/${policy.maxRetries}):`,
          error,
        );

        // Wait with capped exponential backoff, aborting promptly on cancellation.
        const delay = Math.min(Math.pow(2, retryCount) * this.retryBaseDelayMs, policy.capMs);
        await new Promise<void>((resolve, reject) => {
          let settled = false;
          const timeout = setTimeout(() => {
            if (!settled) {
              settled = true;
              resolve();
            }
          }, delay);

          this.cancelToken.token.promise?.then(() => {
            if (!settled) {
              settled = true;
              clearTimeout(timeout);
              reject(new CanceledError("Upload cancelled during retry delay"));
            }
          });
        });

        await this.uploadChunkWithRetryAndCallback(chunkInfo, onComplete, retryCount + 1);
      } else {
        this.logger.error(
          `Chunk [${chunkInfo.index}] upload failed permanently or exhausted retries (${retryCount}):`,
          error,
        );
        throw error;
      }
    }
  }

  private getConcurrency(): number {
    return this.task.policy.chunk_concurrency || this.DEFAULT_CONCURRENCY;
  }

  private initBeforeUploadChunks() {
    this.chunks = utils.getChunks(this.task.blob, this.task.session?.chunk_size);
    const cachedInfo = utils.getResumeCtx(this.task, this.logger);
    if (cachedInfo == null || this.task.chunkProgress.length !== this.chunks.length) {
      this.task.chunkProgress = this.chunks.map(
        (_, index): ChunkProgress => ({
          loaded: 0,
          index,
          acknowledged: false,
        }),
      );
      this.resumedBaselineBytes = 0;
    } else {
      // Reset progress on any chunk not explicitly acknowledged by the server
      // so resume UI and skip logic reflect only server-confirmed chunks.
      let ackBytes = 0;
      this.task.chunkProgress = this.chunks.map((chunk, index): ChunkProgress => {
        const prev = this.task.chunkProgress[index];
        if (prev?.acknowledged && prev.loaded >= chunk.size && chunk.size > 0) {
          ackBytes += chunk.size;
          return { ...prev, index, loaded: chunk.size, acknowledged: true };
        }
        return {
          index,
          loaded: 0,
          etag: prev?.acknowledged ? prev.etag : undefined,
          acknowledged: false,
        };
      });
      this.resumedBaselineBytes = Math.min(this.task.size, Math.max(0, ackBytes));
    }

    this.notifyResumeProgress();
  }

  protected abstract uploadChunk(chunkInfo: ChunkInfo): Promise<unknown>;

  protected updateChunkProgress(loaded: number, index: number, etag?: string) {
    // Serialize progress updates to avoid race conditions in concurrent uploads
    this.progressUpdateMutex = this.progressUpdateMutex.then(async () => {
      this.task.chunkProgress[index].loaded = loaded;
      if (etag) {
        this.task.chunkProgress[index].etag = etag;
      }
      this.notifyResumeProgress();
    });
  }

  private markChunkAcknowledged(index: number, size: number): Promise<void> {
    this.progressUpdateMutex = this.progressUpdateMutex.then(async () => {
      this.task.chunkProgress[index].loaded = size;
      this.task.chunkProgress[index].acknowledged = true;
      this.notifyResumeProgress();
    });
    return this.progressUpdateMutex;
  }

  private markChunkUnacknowledged(index: number): Promise<void> {
    this.progressUpdateMutex = this.progressUpdateMutex.then(async () => {
      if (this.task.chunkProgress[index] && !this.task.chunkProgress[index].acknowledged) {
        this.task.chunkProgress[index].loaded = 0;
        this.notifyResumeProgress();
      }
    });
    return this.progressUpdateMutex;
  }

  private notifyResumeProgress() {
    this.progress = {
      total: this.getProgressInfoItem(utils.sumChunk(this.task.chunkProgress), this.task.file.size),
      chunks: this.chunks.map((chunk, index) => {
        return this.getProgressInfoItem(this.task.chunkProgress[index]?.loaded ?? 0, chunk.size, false);
      }),
    };
    this.subscriber.onProgress(this.progress);
  }

  private updateLocalCache() {
    utils.setResumeCtx(this.task, this.logger);
  }
}
