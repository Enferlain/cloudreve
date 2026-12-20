import dayjs from "dayjs";
import { useSnackbar } from "notistack";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { ContextMenuTypes } from "../../redux/fileManagerSlice.ts";
import {
  closeUploadTaskList,
  openUploadTaskList,
  setUploadProgress,
  setUploadRawFiles,
} from "../../redux/globalStateSlice.ts";
import { useAppDispatch, useAppSelector } from "../../redux/hooks.ts";
import { refreshFileList, updateUserCapacity } from "../../redux/thunks/filemanager.ts";
import SessionManager, { UserSettings } from "../../session";
import { sizeToString } from "../../util";
import useActionDisplayOpt from "../FileManager/ContextMenu/useActionDisplayOpt.ts";
import { FileManagerIndex } from "../FileManager/FileManager.tsx";
import UploadManager, { SelectType } from "./core";
import { UploaderError } from "./core/errors";
import Base, { Status } from "./core/uploader/base.ts";
import { DropFileBackground } from "./DropFile.tsx";
import PasteUploadDialog from "./PasteUploadDialog.tsx";
import TaskList from "./Popup/TaskList.tsx";
import UploadProgressBanner from "./UploadProgressBanner.tsx";
import {
  ArchivedUploadStats,
  archiveTaskIntoStats,
  compactUploaders,
  computeUploadStats,
  emptyArchivedStats,
  EnumerationState,
  UploadSpeedTracker,
  UploadStats,
} from "./stats.ts";

let _dragCounter = 0;

const defaultClipboardImageName = "image.png";

const Uploader = () => {
  const { t, i18n } = useTranslation();
  const dispatch = useAppDispatch();
  const { enqueueSnackbar } = useSnackbar();
  const [uploaders, setUploaders] = useState<Base[]>([]);
  const uploadersRef = useRef<Base[]>([]);
  const archivedStatsRef = useRef<ArchivedUploadStats>(emptyArchivedStats());
  const speedTrackerRef = useRef<UploadSpeedTracker>(new UploadSpeedTracker());
  const enumerationRef = useRef<EnumerationState>({ active: false, files: 0, bytes: 0 });
  const summaryDismissedRef = useRef<boolean>(false);
  const prevSettledRef = useRef<boolean>(false);
  const batchIdRef = useRef<number>(0);
  const notifiedBatchIdRef = useRef<number>(0);
  const lastStatsKeyRef = useRef<string>("");
  const publishStatsRef = useRef<() => void>(() => {});
  const [statsState, setStatsState] = useState<UploadStats>(() => computeUploadStats([]));
  const [dropBgOpen, setDropBgOpen] = useState(false);

  const uploadEnabled = useRef<boolean>(false);

  const totalProgress = useAppSelector((state) => state.globalState.uploadProgress);
  const taskListOpen = useAppSelector((state) => state.globalState.uploadTaskListOpen);
  const parent = useAppSelector((state) => state.fileManager[FileManagerIndex.main].list?.parent);
  const path = useAppSelector((state) => state.fileManager[FileManagerIndex.main].pure_path);
  const policy = useAppSelector((state) => state.fileManager[FileManagerIndex.main].list?.storage_policy);
  const selectFileSignal = useAppSelector((state) => state.globalState.uploadFileSignal);
  const selectFolderSignal = useAppSelector((state) => state.globalState.uploadFolderSignal);
  const uploadRawPromiseId = useAppSelector((state) => state.globalState.uploadRawPromiseId);
  const uploadRawFiles = useAppSelector((state) => state.globalState.uploadRawFiles);

  const displayOpt = useActionDisplayOpt([], ContextMenuTypes.empty, parent, FileManagerIndex.main);
  const exclidrawOpen = useAppSelector((state) => state.globalState.excalidrawViewer?.open);
  const markdownOpen = useAppSelector((state) => state.globalState.markdownViewer?.open);

  useEffect(() => {
    if (!parent || exclidrawOpen || markdownOpen) {
      uploadEnabled.current = false;
      return;
    }
    uploadEnabled.current = displayOpt.showUpload ?? false;
  }, [parent, displayOpt.showUpload, exclidrawOpen, markdownOpen]);

  const fireCompletionNotification = useCallback(
    (stats: UploadStats) => {
      if (!SessionManager.getWithFallback(UserSettings.UploadNotifyComplete)) {
        return;
      }
      if (notifiedBatchIdRef.current === batchIdRef.current) {
        return;
      }
      notifiedBatchIdRef.current = batchIdRef.current;

      const nonCanceled = Math.max(0, stats.totalFiles - stats.canceledFiles);
      const hasIssues = stats.phase !== "completed";
      const title = hasIssues ? t("uploader.phaseCompletedWithErrors") : t("uploader.phaseCompleted");
      const locale = i18n.language || undefined;
      const body = hasIssues
        ? t("uploader.notificationIssuesBody", {
            finished: stats.finishedFiles.toLocaleString(locale),
            total: nonCanceled.toLocaleString(locale),
            failed: stats.failedFiles.toLocaleString(locale),
            interrupted: stats.resumableFiles.toLocaleString(locale),
            canceled: stats.canceledFiles.toLocaleString(locale),
          })
        : t("uploader.notificationCompletedBody", {
            finished: stats.finishedFiles.toLocaleString(locale),
            total: nonCanceled.toLocaleString(locale),
            size: sizeToString(stats.succeededSize),
          });

      if (typeof Notification !== "undefined" && Notification.permission === "granted") {
        try {
          new Notification(title, { body });
          return;
        } catch {
          // Fall through to in-app snackbar when browser blocks Notification construction.
        }
      }
      enqueueSnackbar(`${title}: ${body}`, { variant: hasIssues ? "warning" : "success" });
    },
    [enqueueSnackbar, t, i18n.language],
  );

  const publishStats = useCallback(() => {
    const compacted = compactUploaders(uploadersRef.current, archivedStatsRef.current);
    if (compacted !== null) {
      uploadersRef.current = compacted;
      setUploaders(compacted);
    }

    const stats = computeUploadStats(uploadersRef.current, archivedStatsRef.current, enumerationRef.current);
    const speed = speedTrackerRef.current.sample(
      Date.now(),
      stats.networkBytes,
      stats.phase === "transferring",
      Math.max(0, stats.totalSize - stats.processedSize),
      stats.batchSettled,
    );

    const summaryDismissed = summaryDismissedRef.current;
    const key = [
      stats.totalFiles,
      stats.finishedFiles,
      stats.failedFiles,
      stats.canceledFiles,
      stats.resumableFiles,
      stats.activeFiles,
      stats.queuedFiles,
      stats.preparingFiles,
      stats.transferringFiles,
      stats.finalizingFiles,
      stats.rapidUploadedFiles,
      stats.rapidUploadedSize,
      stats.networkBytes,
      stats.archivedFiles,
      stats.totalSize,
      stats.processedSize,
      stats.succeededSize,
      stats.badgeCount,
      stats.phase,
      stats.batchSettled ? 1 : 0,
      summaryDismissed ? 1 : 0,
      speed.networkSpeed,
      speed.averageSpeed,
      speed.peakSpeed,
      Math.round(speed.elapsedSeconds),
      speed.etaSeconds ?? "",
      enumerationRef.current.active ? 1 : 0,
      enumerationRef.current.files,
      enumerationRef.current.bytes,
    ].join("|");

    if (!prevSettledRef.current && stats.batchSettled) {
      fireCompletionNotification(stats);
    }
    prevSettledRef.current = stats.batchSettled;

    if (key === lastStatsKeyRef.current) {
      return;
    }
    lastStatsKeyRef.current = key;
    setStatsState(stats);
    dispatch(
      setUploadProgress({
        progress: {
          totalSize: stats.totalSize,
          processedSize: stats.processedSize,
          succeededSize: stats.succeededSize,
          totalFiles: stats.totalFiles,
          finishedFiles: stats.finishedFiles,
          failedFiles: stats.failedFiles,
          canceledFiles: stats.canceledFiles,
          resumableFiles: stats.resumableFiles,
          activeFiles: stats.activeFiles,
          queuedFiles: stats.queuedFiles,
          preparingFiles: stats.preparingFiles,
          transferringFiles: stats.transferringFiles,
          finalizingFiles: stats.finalizingFiles,
          rapidUploadedFiles: stats.rapidUploadedFiles,
          rapidUploadedSize: stats.rapidUploadedSize,
          networkBytes: stats.networkBytes,
          networkSpeed: speed.networkSpeed,
          averageSpeed: speed.averageSpeed,
          peakSpeed: speed.peakSpeed,
          etaSeconds: speed.etaSeconds,
          elapsedSeconds: speed.elapsedSeconds,
          archivedFiles: stats.archivedFiles,
          enumeratingFiles: enumerationRef.current.files,
          enumeratingBytes: enumerationRef.current.bytes,
          phase: stats.phase,
          batchSettled: stats.batchSettled,
          summaryDismissed,
          percent: stats.percent,
        },
        count: stats.badgeCount,
      }),
    );
  }, [dispatch, fireCompletionNotification]);

  useEffect(() => {
    publishStatsRef.current = publishStats;
  }, [publishStats]);

  const taskAdded = useCallback(
    (original?: Base) => (tasks: Base[]) => {
      if (original !== undefined) {
        if (tasks.length !== 1 || tasks[0].key() !== original.key()) {
          enqueueSnackbar(t("uploader.fileNotMatchError"), {
            variant: "warning",
          });
          return;
        }
      }

      if (tasks.length > 0) {
        const prev = uploadersRef.current;
        const wasSummaryDismissed = summaryDismissedRef.current;
        const currentStats = computeUploadStats(prev, archivedStatsRef.current);
        const startingFresh =
          original === undefined &&
          currentStats.activeFiles === 0 &&
          (wasSummaryDismissed || (currentStats.failedFiles === 0 && currentStats.resumableFiles === 0));

        if (currentStats.activeFiles === 0) {
          speedTrackerRef.current.reset();
          batchIdRef.current += 1;
        }
        speedTrackerRef.current.markStarted(Date.now());
        if (startingFresh) {
          archivedStatsRef.current = emptyArchivedStats();
        }
        summaryDismissedRef.current = false;
        prevSettledRef.current = false;

        tasks.forEach((task) => task.start());

        let baseList = prev;
        if (original !== undefined) {
          baseList = prev.filter((u) => u.key() !== original.key());
        } else if (startingFresh) {
          baseList = prev.filter((u) => u.status !== Status.finished && u.status !== Status.canceled);
        }
        const next = baseList.length === 0 ? tasks : baseList.concat(tasks);
        // Update ref synchronously so onFileDroppedIn's finally -> publishStats sees new tasks immediately.
        uploadersRef.current = next;
        setUploaders(next);
      }
    },
    [enqueueSnackbar, t],
  );

  const uploadManager = useMemo(() => {
    return new UploadManager({
      // Keep WARN/ERROR only: INFO logs every task object on 90k–300k uploads
      // and leaks gigabytes into the browser console.
      logLevel: "WARN",
      concurrentLimit: Number(SessionManager.getWithFallback(UserSettings.ConcurrentLimit)),
      overwrite: SessionManager.getWithFallback(UserSettings.UploadOverwrite),
      dropZone: document.querySelector("body"),
      onToast: (type, msg) => {
        enqueueSnackbar(msg, { variant: type });
      },
      onDropOver: (_e) => {
        if (!uploadEnabled.current) {
          return;
        }
        _dragCounter++;
        setDropBgOpen((value) => !value);
      },
      onDropLeave: (_e) => {
        if (!uploadEnabled.current) {
          return false;
        }
        _dragCounter--;
        setDropBgOpen((value) => !value);
        return true;
      },
      onProactiveFileAdded: taskAdded(),
      onEnumerationProgress: (state) => {
        enumerationRef.current = state;
        publishStatsRef.current();
      },
      onPoolEmpty: () => {
        publishStatsRef.current();
        setTimeout(() => {
          dispatch(refreshFileList(0));
          dispatch(updateUserCapacity(0));
        }, 1000);
      },
    });
  }, [enqueueSnackbar, taskAdded, dispatch]);

  useEffect(() => {
    uploadManager.setPolicy(policy, path);
  }, [policy, path]);

  const handleUploaderError = useCallback(
    (e: unknown) => {
      if (e instanceof UploaderError) {
        enqueueSnackbar(e.Message(), { variant: "warning" });
      } else {
        enqueueSnackbar(t("application:uploader.unknownError", { msg: e instanceof Error ? e.message : String(e) }), {
          variant: "error",
        });
      }
    },
    [enqueueSnackbar, t],
  );

  const selectFile = useCallback(
    (path: string, type = SelectType.File, original?: Base) => {
      uploadManager
        .select(path, type)
        .then(taskAdded(original))
        .catch((e) => {
          handleUploaderError(e);
        });
    },
    [uploadManager, taskAdded, handleUploaderError],
  );

  const getClipboardFileName = useCallback(
    (f: File) => {
      if (f.type.startsWith("image") && f.name == defaultClipboardImageName) {
        return t("uploader.clipboardDefaultFileName", {
          date: dayjs().valueOf(),
        });
      }
      return f.name;
    },
    [t],
  );

  const addRawFiles = useCallback(
    (files: File[]) => {
      uploadManager.addRawFiles(files, getClipboardFileName).catch((e) => {
        handleUploaderError(e);
      });
    },
    [uploadManager, taskAdded, handleUploaderError, dispatch, getClipboardFileName],
  );

  useEffect(() => {
    if (uploadRawFiles && uploadRawFiles.length > 0) {
      uploadManager.addRawFiles(uploadRawFiles, getClipboardFileName, uploadRawPromiseId).catch((e) => {
        handleUploaderError(e);
      });
      dispatch(setUploadRawFiles({ files: [], promiseId: [] }));
    }
  }, [uploadRawFiles, uploadRawPromiseId, handleUploaderError, uploadManager]);

  useEffect(() => {
    uploadersRef.current = uploaders;
    publishStats();
  }, [uploaders, publishStats]);

  useEffect(() => {
    const unfinished = uploadManager.resumeTasks();
    if (unfinished.length > 0) {
      // Suppress completion notification for interrupted tasks restored on page load.
      prevSettledRef.current = true;
      notifiedBatchIdRef.current = batchIdRef.current;
      const existingKeys = new Set(uploadersRef.current.map((v) => v.key()));
      const merged = [
        ...uploadersRef.current,
        ...unfinished.filter((u) => !existingKeys.has(u.key())),
      ];
      uploadersRef.current = merged;
      setUploaders(merged);
    }

    const timer = setInterval(() => publishStatsRef.current(), 1000);
    return () => {
      clearInterval(timer);
      if (uploadManager) {
        uploadManager.destroy();
      }
    };
  }, []);

  useEffect(() => {
    if (selectFileSignal && selectFileSignal > 0 && path) {
      selectFile(path);
    }
  }, [selectFileSignal]);

  useEffect(() => {
    if (selectFolderSignal && selectFolderSignal > 0 && path) {
      selectFile(path, SelectType.Directory);
    }
  }, [selectFolderSignal]);

  const deleteTask = useCallback((filter: (b: Base) => boolean) => {
    setUploaders((prev) => prev.filter(filter));
  }, []);

  const handleCleanFinished = useCallback(() => {
    const prev = uploadersRef.current;
    const currentStats = computeUploadStats(prev, archivedStatsRef.current);
    const retained: Base[] = [];

    if (currentStats.activeFiles > 0) {
      // While a batch is active, archive removed finished/canceled tasks so
      // aggregate totals and progress remain exact (outside setState updater).
      for (let i = 0; i < prev.length; i++) {
        const u = prev[i];
        if (u.status === Status.finished || u.status === Status.canceled) {
          archiveTaskIntoStats(archivedStatsRef.current, u);
        } else {
          retained.push(u);
        }
      }
    } else {
      // Batch is already settled: clearing completed tasks resets archived
      // counters too so the banner/summary disappears cleanly when nothing unresolved remains.
      for (let i = 0; i < prev.length; i++) {
        const u = prev[i];
        if (u.status !== Status.finished && u.status !== Status.canceled) {
          retained.push(u);
        }
      }
      archivedStatsRef.current = emptyArchivedStats();
      speedTrackerRef.current.reset();
      if (retained.length === 0) {
        summaryDismissedRef.current = false;
        prevSettledRef.current = false;
      }
    }

    uploadersRef.current = retained;
    setUploaders(retained);
    publishStatsRef.current();
  }, []);

  const handleDismissSummary = useCallback(() => {
    summaryDismissedRef.current = true;
    const currentStats = computeUploadStats(uploadersRef.current, archivedStatsRef.current);
    if (currentStats.activeFiles === 0 && currentStats.failedFiles === 0 && currentStats.resumableFiles === 0) {
      archivedStatsRef.current = emptyArchivedStats();
      speedTrackerRef.current.reset();
      prevSettledRef.current = false;
      uploadersRef.current = [];
      setUploaders([]);
    }
    publishStatsRef.current();
  }, []);

  const handleRetryFailed = useCallback(() => {
    let retried = 0;
    for (let i = 0; i < uploadersRef.current.length; i++) {
      const task = uploadersRef.current[i];
      if (task.status === Status.error) {
        task.retry();
        retried += 1;
      }
    }
    if (retried > 0) {
      summaryDismissedRef.current = false;
      prevSettledRef.current = false;
      speedTrackerRef.current.reset();
      speedTrackerRef.current.markStarted(Date.now());
      batchIdRef.current += 1;
      publishStatsRef.current();
    }
  }, []);

  const showBanner =
    !taskListOpen &&
    !!totalProgress &&
    (totalProgress.phase === "enumerating" ||
      (totalProgress.activeFiles ?? 0) > 0 ||
      (!!totalProgress.batchSettled && !totalProgress.summaryDismissed));

  return (
    <>
      <PasteUploadDialog onFilePasted={addRawFiles} />
      <DropFileBackground open={dropBgOpen} />
      <UploadProgressBanner
        progress={totalProgress}
        open={showBanner}
        onOpenTaskList={() => dispatch(openUploadTaskList())}
        onDismissSummary={handleDismissSummary}
        onRetryFailed={handleRetryFailed}
      />
      <TaskList
        progress={totalProgress}
        stats={statsState}
        uploadManager={uploadManager}
        taskList={uploaders}
        open={!!taskListOpen}
        onCancel={deleteTask}
        selectFile={selectFile}
        onClose={() => dispatch(closeUploadTaskList())}
        onCleanFinished={handleCleanFinished}
        onRetryFailed={handleRetryFailed}
        onDismissSummary={handleDismissSummary}
      />
    </>
  );
};

export default Uploader;
