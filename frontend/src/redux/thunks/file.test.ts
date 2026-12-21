import { beforeEach, describe, expect, it, vi } from "vitest";
import { AppError, Code } from "../../api/request.ts";
import { FileType } from "../../api/explorer.ts";

const enqueueSnackbarMock = vi.fn();
const closeSnackbarMock = vi.fn();
const sendMoveFileMock = vi.fn();
const sendRestoreFileMock = vi.fn();
const refreshFileListMock = vi.fn(() => ({ type: "REFRESH" }));
const setFileListMock = vi.fn((payload: unknown) => ({ type: "SET_FILE_LIST", payload }));
const removeTreeCacheMock = vi.fn((payload: unknown) => ({ type: "REMOVE_TREE_CACHE", payload }));
const clearSelectedMock = vi.fn((payload: unknown) => ({ type: "CLEAR_SELECTED", payload }));
const selectOptionMock = vi.fn();

vi.mock("notistack", () => ({
  enqueueSnackbar: (...args: unknown[]) => enqueueSnackbarMock(...args),
  closeSnackbar: (...args: unknown[]) => closeSnackbarMock(...args),
}));

vi.mock("../../i18n.ts", () => ({
  default: {
    exists: () => false,
    t: (k: string, opts?: Record<string, unknown>) => (opts ? `${k}:${JSON.stringify(opts)}` : k),
  },
}));

vi.mock("../../component/Common/Snackbar/snackbar.tsx", () => ({
  DefaultCloseAction: () => null,
  ViewDstAction: () => () => null,
}));
vi.mock("../../component/FileManager/Dialogs/DeleteConfirmation.tsx", () => ({}));
vi.mock("../../component/FileManager/Dialogs/PathSelection.tsx", () => ({}));
vi.mock("../../component/FileManager/Dialogs/Tags.tsx", () => ({}));
vi.mock("../../component/FileManager/Dnd/DndWrappedFile.tsx", () => ({}));
vi.mock("../../component/FileManager/ContextMenu/useActionDisplayOpt.ts", () => ({
  canShowInfo: () => false,
  getActionOpt: () => ({}),
}));
vi.mock("../../component/FileManager/FileManager.tsx", () => ({
  FileManagerIndex: { main: 0, selector: 1 },
}));
vi.mock("../../component/FileManager/TopBar/ViewOptionPopover.tsx", () => ({
  MinPageSize: 50,
}));
vi.mock("../../hooks/useNavigation.tsx", () => ({
  defaultPath: "cloudreve://my",
}));
vi.mock("../fileManagerSlice.ts", () => ({
  addSelected: () => ({}),
  appendTreeCache: () => ({}),
  clearSelected: (payload: unknown) => clearSelectedMock(payload),
  closeContextMenu: () => ({}),
  closeRenameFileModal: () => ({}),
  ContextMenuTypes: {},
  fileUpdated: () => ({}),
  removeSelected: () => ({}),
  removeThumbCache: () => ({}),
  removeTreeCache: (payload: unknown) => removeTreeCacheMock(payload),
  setContextMenu: () => ({}),
  setFileDeleteModal: () => ({}),
  setFileDeleteModalLoading: () => ({}),
  setFileList: (payload: unknown) => setFileListMock(payload),
  setRenameFileModalError: () => ({}),
  setRenameFileModalLoading: () => ({}),
  setSelected: () => ({}),
  setThumbCache: () => ({}),
}));
vi.mock("../globalStateSlice.ts", () => ({
  CreateNewDialogType: {},
  setDirectLinkDialog: () => ({}),
  setExtractArchiveDialog: () => ({}),
  setRemoteDownloadDialog: () => ({}),
  setShareLinkDialog: () => ({}),
  setSidebar: () => ({}),
  updateLockConflicts: () => ({}),
}));
vi.mock("../siteConfigSlice.ts", () => ({
  ConfigLoadState: {},
  Viewers: {},
}));
vi.mock("../../session/index.ts", () => ({
  default: { getWithFallback: () => "" },
  UserSettings: {},
}));
vi.mock("../../session/utils.ts", () => ({
  addRecentUsedColor: () => {},
  addUsedTags: () => {},
}));
vi.mock("../../api/api.ts", () => ({
  getFileDirectLinks: vi.fn(),
  getFileEntityUrl: vi.fn(),
  getFileList: vi.fn(),
  getFileThumb: vi.fn(),
  isNameConflictBatchError: (e: unknown) =>
    e instanceof AppError &&
    !!e.aggregatedError &&
    Object.values(e.aggregatedError).every((v) => v.code === Code.ObjectExist),
  sendCreateFile: vi.fn(),
  sendDeleteFiles: vi.fn(),
  sendEmptyTrash: vi.fn(),
  sendMetadataPatch: vi.fn(),
  sendMoveFile: (req: unknown) => () => sendMoveFileMock(req),
  sendRenameFile: vi.fn(),
  sendRestoreFile: (req: unknown) => () => sendRestoreFileMock(req),
  sendUnlockFiles: vi.fn(),
  setCurrentVersion: vi.fn(),
}));
vi.mock("./download.ts", () => ({
  downloadSingleFile: vi.fn(),
}));
vi.mock("./filemanager.ts", () => ({
  navigateToPath: vi.fn(),
  refreshFileList: (...args: unknown[]) => refreshFileListMock(...args),
  updateUserCapacity: vi.fn(),
}));
vi.mock("./share.ts", () => ({
  queueLoadShareInfo: vi.fn(),
}));
vi.mock("./viewer.ts", () => ({
  openViewer: vi.fn(),
  openViewers: vi.fn(),
}));
vi.mock("./dialog.ts", () => ({
  selectOption: (...args: unknown[]) => selectOptionMock(...args),
  confirmOperation: vi.fn(),
}));
vi.mock("./site.ts", () => ({
  loadSiteConfig: vi.fn(),
  longRunningTaskWithSnackbar: (p: Promise<unknown>) => p,
}));
vi.mock("./index.ts", () => ({
  processFileListDiff: (...args: unknown[]) => processFileListDiffMock(...args),
}));
vi.mock("../store.ts", () => ({}));
vi.mock("./session.ts", () => ({
  default: {},
}));

import { moveFiles, restoreFile } from "./file.ts";

const makeFile = (id: number, path: string) => ({
  id,
  name: path.split("/").pop()!,
  path,
  type: FileType.file,
  size: 10,
  created_at: "2024-01-01T00:00:00Z",
  updated_at: "2024-01-01T00:00:00Z",
  metadata: {},
});

describe("moveFiles & restoreFile truthful batch reporting", () => {
  beforeEach(() => {
    enqueueSnackbarMock.mockReset();
    closeSnackbarMock.mockReset();
    sendMoveFileMock.mockReset();
    sendRestoreFileMock.mockReset();
    refreshFileListMock.mockClear();
    setFileListMock.mockClear();
    removeTreeCacheMock.mockClear();
    clearSelectedMock.mockClear();
    selectOptionMock.mockReset();
  });

  const makeDispatchAndState = (files: ReturnType<typeof makeFile>[], path = "cloudreve://my/dst") => {
    const state = {
      fileManager: {
        0: {
          path,
          list: { files, pagination: { page: 0, page_size: 50, is_cursor: false } },
          selected: {},
        },
        1: { path: "", list: null, selected: {} },
      },
    };
    const getState = () => state as never;
    const dispatch = (action: unknown): unknown => {
      if (typeof action === "function") {
        return (action as (d: unknown, g: unknown) => unknown)(dispatch, getState);
      }
      return action;
    };
    return { dispatch: dispatch as never, getState };
  };

  it("reports completed, skipped, and failed counts on partial moveFiles", async () => {
    const src = [
      makeFile(1, "cloudreve://my/src/ok.txt"),
      makeFile(2, "cloudreve://my/src/skip.txt"),
      makeFile(3, "cloudreve://my/src/fail.txt"),
    ];
    const partialErr = new AppError({
      data: null,
      code: Code.ParamErr,
      msg: "partial",
      aggregated_error: {
        "cloudreve://my/src/skip.txt": { data: null, code: Code.ObjectExist, msg: "exists" },
        "cloudreve://my/src/fail.txt": { data: null, code: Code.IOFailed, msg: "io error" },
      },
    });
    sendMoveFileMock.mockRejectedValueOnce(partialErr);

    const { dispatch, getState } = makeDispatchAndState(src, "cloudreve://my/src");
    await moveFiles(0, src as never, "cloudreve://my/dst", false)(dispatch, getState, undefined);

    expect(removeTreeCacheMock).toHaveBeenCalledWith({ index: 0, value: ["cloudreve://my/src/ok.txt"] });
    expect(enqueueSnackbarMock).toHaveBeenCalledTimes(1);
    const toast = enqueueSnackbarMock.mock.calls[0][0];
    expect(toast.variant).toBe("warning");
    expect(toast.message).toContain("Completed 1 of 3 (1 skipped, 1 failed)");
  });

  it("does not refresh list or report success when copy conflict dialog is cancelled", async () => {
    const src = [makeFile(1, "cloudreve://my/src/dup.txt")];
    sendMoveFileMock.mockRejectedValueOnce(
      new AppError({
        data: null,
        code: Code.ObjectExist,
        msg: "exists",
        aggregated_error: {
          "cloudreve://my/src/dup.txt": { data: null, code: Code.ObjectExist, msg: "exists" },
        },
      }),
    );
    selectOptionMock.mockRejectedValueOnce(new Error("user cancelled"));

    const { dispatch, getState } = makeDispatchAndState(src, "cloudreve://my/dst");
    await moveFiles(0, src as never, "cloudreve://my/dst", true)(dispatch, getState, undefined);

    expect(refreshFileListMock).not.toHaveBeenCalled();
    expect(enqueueSnackbarMock).not.toHaveBeenCalled();
  });

  it("does not refresh file list when copy fails completely", async () => {
    const src = [makeFile(1, "cloudreve://my/src/a.txt")];
    sendMoveFileMock.mockRejectedValueOnce(
      new AppError({ data: null, code: Code.InsufficientCapacity, msg: "quota" }),
    );

    const { dispatch, getState } = makeDispatchAndState(src, "cloudreve://my/dst");
    await moveFiles(0, src as never, "cloudreve://my/dst", true)(dispatch, getState, undefined);

    expect(refreshFileListMock).not.toHaveBeenCalled();
    expect(enqueueSnackbarMock).not.toHaveBeenCalled();
  });

  it("updates only restored items and warns on partial restoreFile", async () => {
    const src = [
      makeFile(1, "cloudreve://trash/ok.txt"),
      makeFile(2, "cloudreve://trash/conflict.txt"),
    ];
    sendRestoreFileMock.mockRejectedValueOnce(
      new AppError({
        data: null,
        code: Code.ParamErr,
        msg: "partial",
        aggregated_error: {
          "cloudreve://trash/conflict.txt": { data: null, code: Code.ObjectExist, msg: "conflict" },
        },
      }),
    );

    const { dispatch, getState } = makeDispatchAndState(src, "cloudreve://trash");
    await restoreFile(0, src as never)(dispatch, getState, undefined);

    expect(removeTreeCacheMock).toHaveBeenCalledWith({ index: 0, value: ["cloudreve://trash/ok.txt"] });
    expect(enqueueSnackbarMock).toHaveBeenCalledTimes(1);
    const toast = enqueueSnackbarMock.mock.calls[0][0];
    expect(toast.variant).toBe("warning");
    expect(toast.message).toContain("Restored 1 of 2 (1 failed)");
  });
});
