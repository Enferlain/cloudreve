import { createSHA256 } from "hash-wasm";
import CrUri from "../../../../util/uri";
import { UploaderError, UploaderErrorName } from "../errors";
import Logger from "../logger";
import { Task } from "../types";
import { ChunkProgress } from "../uploader/chunk";

// sha256File streams the file through WASM sha256 without buffering it
// whole — used for server-side dedup / instant upload.
const hashChunkSize = 8 * 1024 * 1024;
export async function sha256File(file: Blob): Promise<string> {
  const hasher = await createSHA256();
  hasher.init();
  for (let offset = 0; offset < file.size; offset += hashChunkSize) {
    const buf = await file.slice(offset, offset + hashChunkSize).arrayBuffer();
    hasher.update(new Uint8Array(buf));
  }
  if (file.size === 0) {
    hasher.update(new Uint8Array(0));
  }
  return hasher.digest("hex");
}

// 文件分块
export function getChunks(file: Blob, chunkByteSize: number | undefined): Blob[] {
  // 如果 chunkByteSize 比文件大或为0，则直接取文件的大小
  if (!chunkByteSize || chunkByteSize > file.size || chunkByteSize == 0) {
    chunkByteSize = file.size;
  }

  const chunks: Blob[] = [];
  const count = Math.ceil(file.size / chunkByteSize);
  for (let i = 0; i < count; i++) {
    const chunk = file.slice(chunkByteSize * i, i === count - 1 ? file.size : chunkByteSize * (i + 1));
    chunks.push(chunk);
  }

  if (chunks.length == 0) {
    chunks.push(file.slice(0));
  }
  return chunks;
}

export function sumChunk(list: ChunkProgress[]) {
  return list.reduce((data, loaded) => data + loaded.loaded, 0);
}

const resumeKeyPrefix = "cd_upload_ctx_";

function isTask(toBeDetermined: Task | string): toBeDetermined is Task {
  return !!(toBeDetermined as Task).name;
}

export function getResumeCtxKey(task: Task | string): string {
  if (isTask(task)) {
    return `${resumeKeyPrefix}name_${task.name}_dst_${task.dst}_size_${task.size}_policy_${task.policy.id}`;
  }

  return task;
}

export function setResumeCtx(task: Task, logger: Logger) {
  const ctxKey = getResumeCtxKey(task);
  try {
    localStorage.setItem(ctxKey, JSON.stringify(task));
  } catch {
    logger.warn(new UploaderError(UploaderErrorName.WriteCtxFailed, `setResumeCtx failed: ${ctxKey}`));
  }
}

export function removeResumeCtx(task: Task | string, logger: Logger) {
  const ctxKey = getResumeCtxKey(task);
  try {
    localStorage.removeItem(ctxKey);
  } catch {
    logger.warn(new UploaderError(UploaderErrorName.RemoveCtxFailed, `removeResumeCtx failed. key: ${ctxKey}`));
  }
}

export function cleanupResumeCtx(logger: Logger) {
  for (let i = 0; i < localStorage.length; i++) {
    const key = localStorage.key(i);
    if (key && key.startsWith(resumeKeyPrefix)) {
      try {
        localStorage.removeItem(key);
      } catch {
        logger.warn(new UploaderError(UploaderErrorName.RemoveCtxFailed, `removeResumeCtx failed. key: ${key}`));
      }
    }
  }
}

export function getResumeCtx(task: Task | string, logger: Logger): Task | null {
  const ctxKey = getResumeCtxKey(task);
  let localInfoString: string | null = null;
  try {
    localInfoString = localStorage.getItem(ctxKey);
  } catch {
    logger.warn(new UploaderError(UploaderErrorName.ReadCtxFailed, `getResumeCtx failed. key: ${ctxKey}`));
  }

  if (localInfoString == null) {
    return null;
  }

  let localInfo: Task | null = null;
  try {
    localInfo = JSON.parse(localInfoString);
  } catch {
    // 本地信息已被破坏，直接删除
    removeResumeCtx(task, logger);
    logger.warn(new UploaderError(UploaderErrorName.InvalidCtxData, `getResumeCtx failed to parse. key: ${ctxKey}`));
  }

  if (localInfo && localInfo.session && localInfo.session.expires < Math.floor(Date.now() / 1000)) {
    removeResumeCtx(task, logger);
    logger.warn(
      new UploaderError(
        UploaderErrorName.CtxExpired,
        `upload session already expired at ${localInfo.session.expires}. key: ${ctxKey}`,
      ),
    );
    return null;
  }

  return localInfo;
}

export function listResumeCtx(logger: Logger): Task[] {
  const res: Task[] = [];
  for (let i = 0, len = localStorage.length; i < len; i++) {
    const key = localStorage.key(i);
    if (key && key.startsWith(resumeKeyPrefix)) {
      const value = getResumeCtx(key, logger);
      if (value) {
        res.push(value);
      }
    }
  }

  return res;
}

export function OBJtoXML(obj: Record<string, unknown>): string {
  let xml = "";
  for (const prop in obj) {
    xml += "<" + prop + ">";
    if (Array.isArray(obj[prop])) {
      for (const array of obj[prop] as unknown[]) {
        // A real botch fix here
        xml += "</" + prop + ">";
        xml += "<" + prop + ">";

        xml += OBJtoXML(new Object(array) as Record<string, unknown>);
      }
    } else if (typeof obj[prop] == "object") {
      xml += OBJtoXML(new Object(obj[prop]) as Record<string, unknown>);
    } else {
      xml += String(obj[prop]);
    }
    xml += "</" + prop + ">";
  }
  return xml.replace(/<\/?[0-9]{1,}>/g, "");
}

export function getFileInput(id: number, isFolder: boolean): HTMLInputElement {
  const input = document.createElement("input");
  input.type = "file";
  input.id = `upload-file-input-${id}`;
  if (isFolder) {
    input.id = `upload-folder-input-${id}`;
    input.setAttribute("webkitdirectory", "true");
    input.setAttribute("mozdirectory", "true");
  } else {
    input.id = `upload-file-input-${id}`;
    input.multiple = true;
  }
  input.hidden = true;
  document.body.appendChild(input);
  return input;
}

export function pathJoin(parts: string[], sep = "/"): string {
  parts = parts.map((part, index) => {
    if (index) {
      part = part.replace(new RegExp("^" + sep), "");
    }
    if (index !== parts.length - 1) {
      part = part.replace(new RegExp(sep + "$"), "");
    }
    return part;
  });
  return parts.join(sep);
}

function _basename(path: string): string {
  const pathList = path.split("/");
  pathList.pop();
  return pathList.join("/") === "" ? "/" : pathList.join("/");
}

export function trimPrefix(src: string, prefix: string): string {
  if (src.startsWith(prefix)) {
    return src.slice(prefix.length);
  }
  return src;
}

export function getDirectoryUploadDst(dst: string, file: File & { fsPath?: string }): string {
  let relPath = file.webkitRelativePath;
  if (!relPath || relPath == "") {
    relPath = file.fsPath ?? "";
    if (!relPath || relPath == "") {
      return dst;
    }
  }

  const dstCrUrl = new CrUri(dst);
  relPath = trimPrefix(relPath, "/");
  return dstCrUrl
    .join(...relPath.split("/"))
    .parent()
    .toString();
}

// Wrap readEntries in a promise so errors propagate instead of silently
// truncating directory traversal.
async function readEntriesPromise(directoryReader: FileSystemDirectoryReader): Promise<FileSystemEntry[]> {
  return await new Promise((resolve, reject) => {
    directoryReader.readEntries(resolve, reject);
  });
}

async function readFilePromise(fileReader: FileSystemFileEntry, path: string): Promise<File> {
  return await new Promise((resolve, reject) => {
    fileReader.file(
      (file: File) => {
        (file as File & { fsPath?: string }).fsPath = path;
        resolve(file);
      },
      (err) => reject(err ?? new Error(`Failed to read file: ${path}`)),
    );
  });
}

// Get all the entries (files or sub-directories) in a directory by calling readEntries until it returns empty array.
// Any read error is returned alongside entries already discovered so callers never silently drop content.
async function readAllDirectoryEntries(
  directoryReader: FileSystemDirectoryReader,
): Promise<{ entries: FileSystemEntry[]; error?: unknown }> {
  const entries: FileSystemEntry[] = [];
  try {
    let readEntries = await readEntriesPromise(directoryReader);
    while (readEntries.length > 0) {
      entries.push(...readEntries);
      readEntries = await readEntriesPromise(directoryReader);
    }
    return { entries };
  } catch (error) {
    return { entries, error };
  }
}

export type EnumerationProgressCallback = (discoveredFiles: number, discoveredBytes: number) => void;

export interface EnumerationError {
  path: string;
  error: string;
}

export interface DirectoryEnumerationResult {
  files: File[];
  emptyDirs: string[];
  errors: EnumerationError[];
}

const ENUM_FILE_BATCH_SIZE = 32;
const ENUM_QUEUE_COMPACT_THRESHOLD = 4096;
const ENUM_PROGRESS_INTERVAL_MS = 120;

function yieldToEventLoop(): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, 0));
}

function errMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

// Drop handler function returning discovered files, empty directories, and any
// enumeration errors so callers never silently omit unreadable items or empty
// folders.
export async function getAllFileEntriesDetailed(
  dataTransferItemList: DataTransferItemList,
  onProgress?: EnumerationProgressCallback,
): Promise<DirectoryEnumerationResult> {
  const fileEntries: File[] = [];
  const emptyDirs: string[] = [];
  const errors: EnumerationError[] = [];
  let totalBytes = 0;
  let lastReport = Date.now();
  let lastYield = lastReport;

  const report = (force = false) => {
    if (!onProgress) {
      return;
    }
    const now = Date.now();
    if (force || now - lastReport >= ENUM_PROGRESS_INTERVAL_MS) {
      lastReport = now;
      onProgress(fileEntries.length, totalBytes);
    }
  };

  // Use BFS to traverse entire directory/file structure
  let queue: (FileSystemEntry | null)[] = [];
  let head = 0;

  // Unfortunately dataTransferItemList is not iterable i.e. no forEach
  for (let i = 0; i < dataTransferItemList.length; i++) {
    const fileEntry = dataTransferItemList[i].webkitGetAsEntry();
    if (!fileEntry) {
      const file = dataTransferItemList[i].getAsFile();
      if (file) {
        fileEntries.push(file);
        totalBytes += file.size > 0 ? file.size : 0;
      } else {
        errors.push({ path: `<item ${i}>`, error: "Unable to read dropped item" });
      }
      continue;
    }

    queue.push(fileEntry);
  }
  report(true);

  const fileBatch: FileSystemFileEntry[] = [];
  const flushFileBatch = async () => {
    if (fileBatch.length === 0) {
      return;
    }
    const batch = fileBatch.splice(0, fileBatch.length);
    const resolved = await Promise.allSettled(batch.map((entry) => readFilePromise(entry, entry.fullPath)));
    for (let i = 0; i < resolved.length; i++) {
      const item = resolved[i];
      if (item.status === "fulfilled") {
        const f = item.value;
        fileEntries.push(f);
        totalBytes += f.size > 0 ? f.size : 0;
      } else {
        errors.push({ path: batch[i].fullPath || batch[i].name, error: errMessage(item.reason) });
      }
    }
    report();
  };

  while (head < queue.length) {
    const entry = queue[head++];
    if (head >= ENUM_QUEUE_COMPACT_THRESHOLD && head * 2 >= queue.length) {
      queue = queue.slice(head);
      head = 0;
    }
    if (!entry) {
      continue;
    }
    if (entry.isFile) {
      fileBatch.push(entry as FileSystemFileEntry);
      if (fileBatch.length >= ENUM_FILE_BATCH_SIZE) {
        await flushFileBatch();
      }
    } else if (entry.isDirectory) {
      const reader = (entry as FileSystemDirectoryEntry).createReader();
      const { entries, error } = await readAllDirectoryEntries(reader);
      if (error !== undefined) {
        errors.push({ path: entry.fullPath || entry.name, error: errMessage(error) });
      }
      if (entries.length === 0 && error === undefined) {
        emptyDirs.push(entry.fullPath || entry.name);
      } else {
        for (let i = 0; i < entries.length; i++) {
          queue.push(entries[i]);
        }
      }
      report();
    }

    const now = Date.now();
    if (now - lastYield >= ENUM_PROGRESS_INTERVAL_MS) {
      await flushFileBatch();
      lastYield = Date.now();
      await yieldToEventLoop();
    }
  }

  await flushFileBatch();
  report(true);
  return { files: fileEntries, emptyDirs, errors };
}

export async function getAllFileEntries(
  dataTransferItemList: DataTransferItemList,
  onProgress?: EnumerationProgressCallback,
): Promise<File[]> {
  const result = await getAllFileEntriesDetailed(dataTransferItemList, onProgress);
  return result.files;
}

export function isFileDrop(e: DragEvent): boolean {
  return !!e.dataTransfer && e.dataTransfer.types.includes("Files");
}
