// 所有 Uploader 的基类
import { CanceledError, CancelTokenSource } from "axios";
import { EncryptionCipher, PolicyType } from "../../../../api/explorer.ts";
import CrUri from "../../../../util/uri.ts";
import { createUploadSession, deleteUploadSession } from "../api";
import { UploaderError } from "../errors";
import type UploadManager from "../index";
import Logger from "../logger";
import { Task } from "../types";
import * as utils from "../utils";
import { CancelToken } from "../utils/request";
import { validate } from "../utils/validator";
import { EncryptedBlob } from "./encrypt/blob.ts";

export enum Status {
  added,
  resumable,
  initialized,
  queued,
  preparing,
  processing,
  finishing,
  finished,
  error,
  canceled,
}

export interface UploadHandlers {
  onTransition: (newStatus: Status) => void;
  onError: (err: Error) => void;
  onProgress: (data: UploadProgress) => void;
  onMsg: (msg: string, color: MessageColor) => void;
}
export type MessageColor = "error" | "default" | "success" | "warning" | "info" | "loading" | undefined;

export interface UploadProgress {
  total: ProgressCompose;
  chunks?: ProgressCompose[];
}

export interface ProgressCompose {
  size: number;
  loaded: number;
  percent: number;
  fromCache?: boolean;
}

export interface Progress {
  total?: number;
  loaded: number;
}

export interface RetryOption {
  overwrite?: boolean;
  new_prefix?: string;
}

const resumePolicy = [
  PolicyType.local,
  PolicyType.remote,
  PolicyType.qiniu,
  PolicyType.oss,
  PolicyType.onedrive,
  PolicyType.s3,
  PolicyType.ks3,
];
const deleteUploadSessionDelay = 500;

let cachedStorePromise: Promise<typeof import("../../../../redux/store.ts")> | undefined;
function loadStoreModule() {
  if (!cachedStorePromise) {
    cachedStorePromise = import("../../../../redux/store.ts");
  }
  return cachedStorePromise;
}

export const uploadPromisePool: {
  [key: string]: {
    resolve: (value: Task | PromiseLike<Task>) => void;
    reject: (reason?: unknown) => void;
  };
} = {};

export default abstract class Base {
  public child?: Base[];
  public status: Status = Status.added;
  public error?: Error;
  public progress?: UploadProgress;
  // True when materialized via server-side dedup (rapid_uploaded) with zero network transfer.
  public rapidUploaded = false;
  // Bytes already present in chunkProgress from a resumed session before this run started.
  public resumedBaselineBytes = 0;

  public id = ++Base.id;
  private static id = 0;

  protected logger: Logger;
  protected subscriber: UploadHandlers;
  // Lazily allocated so 90k–300k queued tasks do not eagerly allocate Promises.
  private _cancelToken?: CancelTokenSource;
  private canceled = false;
  protected get cancelToken(): CancelTokenSource {
    if (!this._cancelToken) {
      this._cancelToken = CancelToken.source();
      if (this.canceled) {
        this._cancelToken.cancel();
      }
    }
    return this._cancelToken;
  }

  public lastTime = Date.now();
  public startTime = Date.now();
  public promiseId: string | undefined;

  constructor(
    public task: Task,
    protected manager: UploadManager,
  ) {
    this.logger = new Logger(this.manager.logger.level, "UPLOADER", this.id);
    this.logger.info("Initialize new uploader for task: ", task);
    this.subscriber = {
       
      onTransition: (_newStatus: Status) => {},
      onError: (_err: Error) => {},
      onProgress: (_data: UploadProgress) => {},
      onMsg: (_msg, _color: MessageColor) => {},
       
    };
  }

  public subscribe = (handlers: UploadHandlers) => {
    this.subscriber = handlers;
  };

  public start = async () => {
    this.logger.info("Activate uploading task");
    this.transit(Status.initialized);
    this.lastTime = this.startTime = Date.now();

    try {
      validate(this.task.file, this.task.policy);
    } catch (e) {
      this.logger.error("File validate failed with error:", e);
      this.setError(e as Error);
      return;
    }

    this.logger.info("Enqueued in manager pool");
    this.transit(Status.queued);
    this.manager.pool.enqueue(this).catch((e) => {
      this.logger.info("Upload task failed with error:", e);
      this.setError(e);
    });
  };

  public run = async () => {
    if (this.canceled || this.status === Status.canceled) {
      this.status = Status.canceled;
      return;
    }
    this.logger.info("Start upload task, create upload session...");
    this.transit(Status.preparing);
    const cachedInfo = utils.getResumeCtx(this.task, this.logger);
    // Compute full content SHA-256 to establish reliable source identity for
    // both resume verification and (for unencrypted policies when dedup is
    // enabled) server-side dedup. Never reuse a cached session without an
    // exact full-content SHA-256 match.
    // Cache lazy redux store lookup once to avoid per-file dynamic import overhead
    // in large (90k+) batches while still breaking the static import cycle.
    const storeMod = await loadStoreModule();
    const dedupEnabled = !!storeMod.store.getState().siteConfig.basic.config.upload_dedup && !this.task.policy.encryption;
    const isResumable = cachedInfo != null || resumePolicy.includes(this.task.policy.type);
    let sourceSha256: string | undefined;
    if (dedupEnabled || isResumable) {
      try {
        sourceSha256 = await utils.sha256File(this.task.file);
      } catch (e) {
        this.logger.warn("Failed to compute full SHA-256 for upload identity:", e);
      }
    }
    this.task.sourceSha256 = sourceSha256;

    const canResume =
      cachedInfo != null &&
      !!sourceSha256 &&
      !!cachedInfo.sourceSha256 &&
      cachedInfo.sourceSha256 === sourceSha256;

    if (cachedInfo != null && !canResume) {
      this.logger.warn("Cached upload session does not match current file SHA-256; starting fresh upload.");
      utils.removeResumeCtx(this.task, this.logger);
    }

    if (!canResume) {
      const crUri = new CrUri(this.task.dst);
      crUri.join(this.task.name);
      // Never send plaintext hash for encrypted policies (ciphertext uses a
      // random IV and sending plaintext hash would leak content identity).
      const hash = dedupEnabled ? sourceSha256 : undefined;
      this.task.session = await createUploadSession(
        {
          uri: crUri.toString(),
          size: this.task.file.size,
          policy_id: this.task.policy.id,
          last_modified: Number.isFinite(this.task.file.lastModified) ? this.task.file.lastModified : undefined,
          mime_type: this.task.file.type,
          entity_type: this.task.overwrite ? "version" : undefined,
          encryption_supported:
            this.task.policy.encryption && "crypto" in window ? [EncryptionCipher.aes256ctr] : undefined,
          hash,
        },
        this.cancelToken.token,
      );
      this.logger.info("Upload session created:", this.task.session);
    } else {
      this.task.session = cachedInfo!.session;
      this.task.resumed = true;
      this.task.chunkProgress = cachedInfo!.chunkProgress;
      this.logger.info("Resume upload from verified cached ctx:", cachedInfo);
    }

    if (this.task.session?.rapid_uploaded) {
      // Instant upload: server materialized the file from an identical
      // existing entity — nothing to transfer.
      this.logger.info("Rapid upload: identical content already exists on server");
      this.rapidUploaded = true;
      this.progress = {
        total: this.getProgressInfoItem(this.task.size, this.task.size),
      };
      this.subscriber.onProgress(this.progress);
      this.transit(Status.finished);
      return;
    }

    if (this.task.session?.encrypt_metadata && !this.task.policy?.relay) {
      // Check browser support for encryption
      if (!("crypto" in window)) {
        this.logger.error("Encryption is not supported in this browser");
        this.setError(new Error("Web Crypto API is not supported in this browser"));
        return;
      }

      const encryptedBlob = new EncryptedBlob(this.task.file, this.task.session?.encrypt_metadata);
      this.task.blob = encryptedBlob;
    } else {
      this.task.blob = this.task.file;
    }

    this.transit(Status.processing);
    await this.upload();
    if (this.status !== Status.finishing) {
      this.transit(Status.finishing);
    }
    await this.afterUpload();
    utils.removeResumeCtx(this.task, this.logger);
    this.progress = {
      total: this.getProgressInfoItem(this.task.size, this.task.size),
    };
    this.subscriber.onProgress(this.progress);
    this.transit(Status.finished);
    this.logger.info("Upload task completed");
  };

  public abstract upload(): Promise<unknown>;
  protected async afterUpload(): Promise<unknown> {
    return;
  }

  public cancel = async () => {
    if (this.status === Status.finished || this.canceled) {
      return;
    }

    this.canceled = true;
    this._cancelToken?.cancel();
    await this.cancelUploadSession();
    this.transit(Status.canceled);
  };

  public retry = (opt?: RetryOption) => {
    this.reset();
    if (opt?.overwrite) {
      this.task.overwrite = true;
    } else if (opt?.new_prefix) {
      this.task.name = opt.new_prefix + this.task.name;
    }
    this.start();
  };

  protected reset = () => {
    this._cancelToken = undefined;
    this.canceled = false;
    this.rapidUploaded = false;
    this.resumedBaselineBytes = 0;
    this.progress = {
      total: {
        size: 0,
        loaded: 0,
        percent: 0,
      },
    };
  };

  protected setError(e: Error) {
    if (e instanceof CanceledError) {
      return;
    }

    if (!(e instanceof UploaderError && e.Retryable()) || !resumePolicy.includes(this.task.policy.type)) {
      this.logger.warn("Non-resume error occurs, clean resume ctx cache");
      this.cancelUploadSession();
    }

    this.status = Status.error;
    this.error = e;
    this.settlePromise(Status.error);
    this.subscriber.onError(e);
  }

  protected cancelUploadSession = (): Promise<void> => {
    return new Promise<void>((resolve) => {
      utils.removeResumeCtx(this.task, this.logger);
      const session = this.task.session;
      if (session?.session_id) {
        setTimeout(() => {
          deleteUploadSession(session.session_id as string, session.uri as string)
            .catch((e) => {
              this.logger.warn("Failed to cancel upload session: ", e);
            })
            .finally(() => {
              resolve();
            });
        }, deleteUploadSessionDelay);
      } else {
        resolve();
      }
    });
  };

  private settlePromise(status: Status) {
    if (!this.promiseId) {
      return;
    }
    const promise = uploadPromisePool[this.promiseId];
    delete uploadPromisePool[this.promiseId];
    this.promiseId = undefined;
    if (!promise) {
      return;
    }
    if (status === Status.finished) {
      promise.resolve(this.task);
    } else {
      promise.reject(this.error ?? new Error("Upload did not complete"));
    }
  }

  protected transit(status: Status) {
    this.status = status;
    if (status === Status.finished || status === Status.error || status === Status.canceled) {
      this.settlePromise(status);
    }
    this.subscriber.onTransition(status);
  }

  public getProgressInfoItem(loaded: number, size: number, fromCache?: boolean): ProgressCompose {
    const safeSize = Number.isFinite(size) && size > 0 ? size : 0;
    const safeLoaded = Number.isFinite(loaded) && loaded > 0 ? Math.min(safeSize, loaded) : 0;
    const percent = safeSize === 0 ? 100 : Math.min(100, Math.max(0, (safeLoaded / safeSize) * 100));
    return {
      size: safeSize,
      loaded: safeLoaded,
      percent,
      ...(fromCache == null ? {} : { fromCache }),
    };
  }

  public key(): string {
    return utils.getResumeCtxKey(this.task);
  }
}
