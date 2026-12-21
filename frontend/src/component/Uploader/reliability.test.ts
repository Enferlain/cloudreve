import { describe, expect, it, vi } from "vitest";

vi.mock("../../i18n.ts", () => ({
  default: { t: (k: string) => k },
}));

vi.mock("./core/errors", () => ({
  UploaderErrorName: {
    WriteCtxFailed: "WriteCtxFailed",
    RemoveCtxFailed: "RemoveCtxFailed",
    ReadCtxFailed: "ReadCtxFailed",
    InvalidCtxData: "InvalidCtxData",
    CtxExpired: "CtxExpired",
  },
  UploaderError: class UploaderError extends Error {
    public name: string;
    constructor(name: string, msg: string) {
      super(msg);
      this.name = name;
    }
  },
}));

import { getAllFileEntriesDetailed, getResumeCtx, removeResumeCtx, sha256File } from "./core/utils/helper.ts";
import Base, { Status } from "./core/uploader/base.ts";
import { createUploadSession } from "./core/api";
import { PolicyType } from "../../api/explorer.ts";

vi.mock("./core/api", () => ({
  createUploadSession: vi.fn(),
  deleteUploadSession: vi.fn().mockResolvedValue(undefined),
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

vi.mock("./core/utils/helper.ts", async () => {
  const actual = await vi.importActual<typeof import("./core/utils/helper.ts")>("./core/utils/helper.ts");
  return {
    ...actual,
    getResumeCtx: vi.fn(),
    removeResumeCtx: vi.fn(),
    sha256File: vi.fn(),
  };
});

class TestUploader extends Base {
  public uploadCalled = false;
  public upload = async () => {
    this.uploadCalled = true;
  };
}

function fakeDirReader(pages: FileSystemEntry[][], failOnPage?: number, errMsg = "permission denied") {
  let i = 0;
  return {
    readEntries(success: (entries: FileSystemEntry[]) => void, error?: (err: unknown) => void) {
      if (failOnPage !== undefined && i === failOnPage) {
        error?.(new Error(errMsg));
        return;
      }
      success(pages[i++] ?? []);
    },
  } as unknown as FileSystemDirectoryReader;
}

function fakeFileEntry(fullPath: string, content: string, fail = false): FileSystemFileEntry {
  return {
    isFile: true,
    isDirectory: false,
    name: fullPath.split("/").pop() || fullPath,
    fullPath,
    file(success: (f: File) => void, error?: (err: unknown) => void) {
      if (fail) {
        error?.(new Error(`unreadable: ${fullPath}`));
        return;
      }
      success(new File([content], fullPath.split("/").pop() || "f"));
    },
  } as unknown as FileSystemFileEntry;
}

function fakeDirEntry(fullPath: string, reader: FileSystemDirectoryReader): FileSystemDirectoryEntry {
  return {
    isFile: false,
    isDirectory: true,
    name: fullPath.split("/").pop() || fullPath,
    fullPath,
    createReader: () => reader,
  } as unknown as FileSystemDirectoryEntry;
}

function fakeItems(entries: FileSystemEntry[]): DataTransferItemList {
  return {
    length: entries.length,
    ...Object.fromEntries(entries.map((entry, idx) => [idx, { webkitGetAsEntry: () => entry, getAsFile: () => null }])),
  } as unknown as DataTransferItemList;
}

describe("getAllFileEntriesDetailed", () => {
  it("reports unreadable directories and files instead of silently omitting them", async () => {
    const ok = fakeFileEntry("/root/ok.txt", "hello");
    const badFile = fakeFileEntry("/root/bad.txt", "", true);
    const badDir = fakeDirEntry("/root/private", fakeDirReader([], 0, "EACCES"));
    const midFailDir = fakeDirEntry(
      "/root/partial",
      fakeDirReader([[fakeFileEntry("/root/partial/a.txt", "a")]], 1, "IO error"),
    );
    const emptyDir = fakeDirEntry("/root/empty", fakeDirReader([]));

    const root = fakeDirEntry("/root", fakeDirReader([[ok, badFile, badDir, midFailDir, emptyDir]]));
    const res = await getAllFileEntriesDetailed(fakeItems([root]));

    expect(res.files.map((f) => f.name)).toEqual(["ok.txt", "a.txt"]);
    expect(res.emptyDirs).toEqual(["/root/empty"]);
    expect(res.errors).toHaveLength(3);
    expect(res.errors.map((e) => e.path)).toEqual(["/root/private", "/root/partial", "/root/bad.txt"]);
  });

  it("handles completely empty drop with zero false errors", async () => {
    const empty = fakeDirEntry("/just-empty", fakeDirReader([]));
    const onProgress = vi.fn();
    const res = await getAllFileEntriesDetailed(fakeItems([empty]), onProgress);

    expect(res.files).toEqual([]);
    expect(res.emptyDirs).toEqual(["/just-empty"]);
    expect(res.errors).toEqual([]);
    expect(onProgress).toHaveBeenCalled();
  });
});

describe("Base.run browser resume identity verification", () => {
  const makeUploader = (cached: Record<string, unknown> | null) => {
    vi.mocked(getResumeCtx).mockReturnValue(cached as never);
    vi.mocked(removeResumeCtx).mockClear();
    vi.mocked(createUploadSession).mockReset();
    vi.mocked(createUploadSession).mockResolvedValue({
      session_id: "fresh-session",
      uri: "cloudreve://my/doc.bin",
      chunk_size: 1024,
      expires: Date.now() + 3600_000,
    } as never);

    const file = new File(["new-content"], "doc.bin", { type: "application/octet-stream", lastModified: 1700000000000 });
    const uploader = new TestUploader(
      {
        file,
        name: "doc.bin",
        dst: "cloudreve://my",
        size: file.size,
        policy: { id: "pol-1", type: PolicyType.local, encryption: false } as never,
        type: 0 as never,
      } as never,
      { logger: { level: 0 } } as never,
    );
    return uploader;
  };

  it("discards cached session when full-content SHA-256 differs", async () => {
    vi.mocked(sha256File).mockResolvedValue("b".repeat(64));
    const uploader = makeUploader({
      sourceSha256: "a".repeat(64),
      session: { session_id: "stale-session", uri: "cloudreve://my/doc.bin" },
      chunkProgress: [{ size: 11, loaded: 11, percent: 100 }],
    });

    await uploader.run();

    expect(removeResumeCtx).toHaveBeenCalledTimes(2); // once for stale ctx, once after finish
    expect(createUploadSession).toHaveBeenCalledTimes(1);
    expect(uploader.task.resumed).toBeFalsy();
    expect(uploader.task.session?.session_id).toBe("fresh-session");
    expect(uploader.uploadCalled).toBe(true);
    expect(uploader.status).toBe(Status.finished);
  });

  it("discards cached session when hashing fails instead of resuming blindly", async () => {
    vi.mocked(sha256File).mockRejectedValue(new Error("WebCrypto unavailable"));
    const uploader = makeUploader({
      sourceSha256: "a".repeat(64),
      session: { session_id: "stale-session", uri: "cloudreve://my/doc.bin" },
      chunkProgress: [{ size: 11, loaded: 11, percent: 100 }],
    });

    await uploader.run();

    expect(removeResumeCtx).toHaveBeenCalled();
    expect(createUploadSession).toHaveBeenCalledTimes(1);
    expect(uploader.task.resumed).toBeFalsy();
    expect(uploader.task.session?.session_id).toBe("fresh-session");
    expect(uploader.status).toBe(Status.finished);
  });

  it("discards legacy cached session missing verified sourceSha256", async () => {
    vi.mocked(sha256File).mockResolvedValue("a".repeat(64));
    const uploader = makeUploader({
      session: { session_id: "legacy-session", uri: "cloudreve://my/doc.bin" },
      chunkProgress: [{ size: 11, loaded: 11, percent: 100 }],
    });

    await uploader.run();

    expect(removeResumeCtx).toHaveBeenCalled();
    expect(createUploadSession).toHaveBeenCalledTimes(1);
    expect(uploader.task.resumed).toBeFalsy();
    expect(uploader.task.session?.session_id).toBe("fresh-session");
    expect(uploader.status).toBe(Status.finished);
  });
});
