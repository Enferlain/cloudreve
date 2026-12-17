import { beforeEach, describe, expect, it, vi } from "vitest";
import { FileResponse, FileType, NavigatorCapability } from "../../../api/explorer.ts";

vi.mock("../../../component/Common/Snackbar/snackbar.tsx", () => ({
  DefaultCloseAction: () => null,
}));

vi.mock("../../../redux/thunks/viewer.ts", () => ({}));

vi.mock("../../../redux/globalStateSlice.ts", () => ({}));

vi.mock("../../../router/index.tsx", () => ({
  router: {},
}));

vi.mock("../../../i18n.ts", () => ({
  default: { t: (k: string) => k },
}));

vi.mock("../../../api/request.ts", () => ({}));

vi.mock("../../../hooks/useNavigation.tsx", () => ({
  defaultPath: "cloudreve://my",
}));

vi.mock("../FileManager.tsx", () => ({
  FileManagerIndex: { main: 0, selector: 1 },
}));

import fileManagerReducer, {
  applyListResponse,
  ContextMenuTypes,
  FileManagerState,
} from "../../../redux/fileManagerSlice.ts";
import Boolset from "../../../util/boolset.ts";
import { FileManagerIndex } from "../FileManager.tsx";

const { currentLoginOrNull, currentUser, currentUserGroupPermission } = vi.hoisted(() => ({
  currentLoginOrNull: vi.fn(),
  currentUser: vi.fn(),
  currentUserGroupPermission: vi.fn(),
}));

vi.mock("../../../session", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../../session")>();
  return {
    ...actual,
    default: {
      ...actual.default,
      currentLoginOrNull,
      currentUser,
      currentUserGroupPermission,
      getWithFallback: vi.fn(() => "list"),
      get: vi.fn(() => undefined),
    },
  };
});

vi.mock("../../../redux/siteConfigSlice.ts", () => ({
  Viewers: {},
  ViewersByID: {},
}));

vi.mock("../../../redux/hooks.ts", () => ({
  useAppSelector: vi.fn(),
}));

import { getActionOpt } from "./useActionDisplayOpt.ts";

function makeCap(...bits: NavigatorCapability[]): string {
  const bs = new Boolset();
  bits.forEach((b) => bs.set(b, true));
  return bs.toString();
}

describe("useActionDisplayOpt shared_with_me collaboration", () => {
  beforeEach(() => {
    currentLoginOrNull.mockReturnValue({
      user: { id: "u2", group: { direct_link_batch_size: 10 } },
    });
    currentUser.mockReturnValue({ id: "u2", group: { direct_link_batch_size: 10 } });
    currentUserGroupPermission.mockReturnValue(new Boolset());
  });

  const fullCollabCap = "w8eJ";
  // Verify "w8eJ" from bug report enables create, upload, rename, delete, soft_delete:
  const decodedFull = new Boolset(fullCollabCap);
  expect(decodedFull.enabled(NavigatorCapability.create_file)).toBe(true);
  expect(decodedFull.enabled(NavigatorCapability.upload_file)).toBe(true);
  expect(decodedFull.enabled(NavigatorCapability.rename_file)).toBe(true);
  expect(decodedFull.enabled(NavigatorCapability.delete_file)).toBe(true);
  expect(decodedFull.enabled(NavigatorCapability.soft_delete)).toBe(true);

  const readOnlyCap = makeCap(
    NavigatorCapability.download_file,
    NavigatorCapability.list_file,
    NavigatorCapability.info,
    NavigatorCapability.enter_folder,
  );

  it("enables upload, new folder, and new file inside collaborative shared_with_me parent", () => {
    const parent: FileResponse = {
      id: "eVTW",
      name: "Family Shared",
      path: "cloudreve://shared_with_me/eVTW",
      type: FileType.folder,
      size: 0,
      created_at: "",
      updated_at: "",
      owned: false,
      capability: fullCollabCap,
    };

    const newOpt = getActionOpt([], undefined, ContextMenuTypes.new, parent, FileManagerIndex.main);
    expect(newOpt.showCreateFolder).toBe(true);
    expect(newOpt.showCreateFile).toBe(true);
    expect(newOpt.showUpload).toBe(true);

    const emptyOpt = getActionOpt([], undefined, ContextMenuTypes.empty, parent, FileManagerIndex.main);
    expect(emptyOpt.showCreateFolder).toBe(true);
    expect(emptyOpt.showUpload).toBe(true);
  });

  it("keeps create/upload disabled on read-only shared_with_me parent and synthetic root", () => {
    const readOnlyParent: FileResponse = {
      id: "ro1",
      name: "ReadOnly",
      path: "cloudreve://shared_with_me/ro1",
      type: FileType.folder,
      size: 0,
      created_at: "",
      updated_at: "",
      owned: false,
      capability: readOnlyCap,
    };
    const roOpt = getActionOpt([], undefined, ContextMenuTypes.new, readOnlyParent, FileManagerIndex.main);
    expect(roOpt.showCreateFolder).toBe(false);
    expect(roOpt.showCreateFile).toBe(false);
    expect(roOpt.showUpload).toBe(false);

    const syntheticRoot: FileResponse = {
      id: "root",
      name: "",
      path: "cloudreve://shared_with_me",
      type: FileType.folder,
      size: 0,
      created_at: "",
      updated_at: "",
      owned: true,
      capability: makeCap(NavigatorCapability.list_file, NavigatorCapability.enter_folder),
    };
    const rootOpt = getActionOpt([], undefined, ContextMenuTypes.new, syntheticRoot, FileManagerIndex.main);
    expect(rootOpt.showCreateFolder).toBe(false);
    expect(rootOpt.showUpload).toBe(false);
  });

  it("enables delete and rename on collaborative shared_with_me entries while keeping read-only restricted", () => {
    const collabFile: FileResponse = {
      id: "f1",
      name: "photo.jpg",
      path: "cloudreve://shared_with_me/eVTW/photo.jpg",
      type: FileType.file,
      size: 100,
      created_at: "",
      updated_at: "",
      owned: false,
      capability: fullCollabCap,
    };

    const opt = getActionOpt([collabFile], undefined, ContextMenuTypes.file, undefined, FileManagerIndex.main);
    expect(opt.showDelete).toBe(true);
    expect(opt.showRename).toBe(true);
    expect(opt.showTags).toBe(true);
    expect(opt.showCustomProps).toBe(true);
    expect(opt.showShare).toBe(false);
    expect(opt.showAcl).toBe(false);
    expect(opt.showCopy).toBe(false);
    expect(opt.showMove).toBe(false);

    const roFile: FileResponse = { ...collabFile, capability: readOnlyCap };
    const roOpt = getActionOpt([roFile], undefined, ContextMenuTypes.file, undefined, FileManagerIndex.main);
    expect(roOpt.showDelete).toBe(false);
    expect(roOpt.showRename).toBe(false);
    expect(roOpt.showTags).toBe(false);
    expect(roOpt.showDownload).toBe(true);
  });

  it("caches list.parent in fm.tree on applyListResponse for breadcrumb name lookup", () => {
    const parent: FileResponse = {
      id: "eVTW",
      name: "Family Shared",
      path: "cloudreve://shared_with_me/eVTW",
      type: FileType.folder,
      size: 0,
      created_at: "",
      updated_at: "",
      owned: false,
      capability: fullCollabCap,
    };
    const initial = fileManagerReducer(
      undefined,
      applyListResponse({
        index: 0,
        value: {
          parent,
          files: [],
          pagination: { page: 0, page_size: 50, is_cursor: true },
          props: { order_by_options: [], order_direction_options: [], max_page_size: 100 },
          context_hint: "",
        },
      }),
    ) as Record<number, FileManagerState>;

    expect(initial[0].tree["cloudreve://shared_with_me/eVTW"]?.file?.name).toBe("Family Shared");
  });
});
