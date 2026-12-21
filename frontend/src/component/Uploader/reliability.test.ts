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

import { getAllFileEntriesDetailed } from "./core/utils/helper.ts";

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
