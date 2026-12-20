import {
  ArrowCircleUpOutlined,
  ExpandMoreRounded,
  InfoOutlined,
  SpeedOutlined,
  TrendingUpRounded,
} from "@mui/icons-material";
import {
  Box,
  Button,
  Dialog,
  IconButton,
  LinearProgress,
  Paper,
  Slide,
  SlideProps,
  Stack,
  styled,
  Tooltip,
  Typography,
} from "@mui/material";
import { useTheme } from "@mui/material/styles";
import useMediaQuery from "@mui/material/useMediaQuery";
import dayjs from "dayjs";
import React, { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { Virtuoso } from "react-virtuoso";
import { defaultPath } from "../../../hooks/useNavigation.tsx";
import { UploadProgressTotal } from "../../../redux/globalStateSlice.ts";
import { useAppSelector } from "../../../redux/hooks.ts";
import SessionManager, { UserSettings } from "../../../session";
import { sizeToString } from "../../../util";
import { formatDuration } from "../../../util/datetime.ts";
import Nothing from "../../Common/Nothing.tsx";
import Add from "../../Icons/Add.tsx";
import CheckmarkCircle from "../../Icons/CheckmarkCircle.tsx";
import ClockFilled from "../../Icons/ClockFilled.tsx";
import CloudArrowIUp from "../../Icons/CloudArrowIUp.tsx";
import Dismiss from "../../Icons/Dismiss.tsx";
import HardDriveOutlined from "../../Icons/HardDriveOutlined.tsx";
import MoreHorizontal from "../../Icons/MoreHorizontal.tsx";
import WarningOutlined from "../../Icons/WarningOutlined.tsx";
import UploadManager from "../core";
import Base, { Status } from "../core/uploader/base";
import { UploadStats } from "../stats.ts";
import MoreActions from "./MoreActions.js";
import UploadTask from "./UploadTask.tsx";

const Transition = React.forwardRef(function Transition(props: SlideProps, ref) {
  return <Slide direction="up" ref={ref} {...props} />;
});

const StyledDialog = styled(Dialog)(({ theme }) => ({
  margin: 0,
  position: "fixed",
  inset: "-1!important",
  "& .MuiDialog-paper": {
    border: `1px solid ${theme.palette.divider}`,
    overflow: "hidden",
    display: "flex",
    flexDirection: "column",
    width: "100%",
    height: "100%",
    margin: 0,
    borderRadius: 0,
  },
}));

const sorters: {
  [key: string]: (a: Base, b: Base) => number;
} = {
  default: (a, b) => a.id - b.id,
  reverse: (a, b) => b.id - a.id,
};

const filters: {
  [key: string]: (u: Base) => boolean;
} = {
  default: (_u) => true,
  ongoing: (u) => u.status < Status.finished,
  failed: (u) => u.status === Status.error || u.status === Status.resumable,
};

export interface TaskListProps {
  open: boolean;
  onClose: () => void;
  selectFile: (path: string) => void;
  taskList: Base[];
  onCancel: (filter: (u: Base) => boolean) => void;
  uploadManager: UploadManager;
  progress?: UploadProgressTotal;
  stats: UploadStats;
  onCleanFinished: () => void;
  onRetryFailed: () => void;
  onDismissSummary: () => void;
}

export default function TaskList({
  open,
  onClose,
  selectFile,
  taskList,
  onCancel,
  uploadManager,
  progress,
  stats,
  onCleanFinished,
  onRetryFailed,
  onDismissSummary,
}: TaskListProps) {
  const { t, i18n } = useTranslation("application", { keyPrefix: "uploader" });
  const locale = i18n.language || undefined;
  const theme = useTheme();
  const fullScreen = useMediaQuery(theme.breakpoints.down("md"));
  const path = useAppSelector((state) => state.fileManager[0].pure_path);
  const [useAvgSpeed, setUseAvgSpeed] = useState<boolean>(
    SessionManager.getWithFallback(UserSettings.UseAvgSpeed) as boolean,
  );
  const [anchorEl, setAnchorEl] = useState<null | HTMLElement>(null);
  const [filter, setFilter] = useState<string>(SessionManager.getWithFallback(UserSettings.TaskFilter) as string);
  const [sorter, setSorter] = useState<string>(SessionManager.getWithFallback(UserSettings.TaskSorter) as string);
  const [refreshList, setRefreshList] = useState(false);

  const handleActionClick = (event: React.MouseEvent<HTMLElement>) => {
    setAnchorEl(event.currentTarget);
  };

  const handleActionClose = () => {
    setAnchorEl(null);
  };

  const close = (_e: unknown, reason: string) => {
    if (reason !== "backdropClick") {
      onClose();
    }
  };

  const handleCloseButton = () => {
    if (stats.batchSettled) {
      onDismissSummary();
    }
    onClose();
  };

  const phase = stats.phase;
  const nonCanceled = Math.max(0, stats.totalFiles - stats.canceledFiles);
  const remainingFiles = stats.activeFiles + stats.resumableFiles;
  const issueFiles = stats.failedFiles + stats.resumableFiles;
  const networkSpeed = progress?.networkSpeed ?? 0;
  const averageSpeed = progress?.averageSpeed ?? 0;
  const peakSpeed = progress?.peakSpeed ?? 0;
  const elapsedSeconds = progress?.elapsedSeconds ?? 0;
  const etaSeconds = progress?.etaSeconds ?? null;
  const isEnumerating = phase === "enumerating";
  const isFinalizing = phase === "finalizing";
  const isCompletedClean = phase === "completed";
  const displayPercent = (() => {
    const raw = stats.percent;
    if (!isCompletedClean && nonCanceled > 0 && stats.finishedFiles < nonCanceled && raw >= 99.95) {
      return "99.9%";
    }
    return raw === 100 || raw === 0 ? `${Math.round(raw)}%` : `${raw.toFixed(1)}%`;
  })();
  const hasIssues = phase === "completed_with_errors" || phase === "paused" || stats.failedFiles > 0;
  const isIndeterminate = isEnumerating || (phase === "preparing" && stats.processedSize === 0);
  const allDedupSoFar =
    stats.rapidUploadedFiles > 0 && stats.networkBytes === 0 && (phase === "completed" || phase === "finalizing");

  const succeededPct =
    stats.totalSize > 0
      ? Math.min(100, Math.max(0, (stats.succeededSize / stats.totalSize) * 100))
      : nonCanceled > 0
        ? (stats.finishedFiles / nonCanceled) * 100
        : 0;
  const issuePct = hasIssues && stats.batchSettled ? Math.max(0, 100 - succeededPct) : 0;

  const phaseTitle = (() => {
    switch (phase) {
      case "enumerating":
        return t("phaseEnumerating");
      case "preparing":
        return t("phasePreparing");
      case "transferring":
        return t("uploadingFiles");
      case "finalizing":
        return t("phaseFinalizing");
      case "paused":
        return t("phasePaused");
      case "completed":
        return t("phaseCompleted");
      case "completed_with_errors":
        return t("phaseCompletedWithErrors");
      default:
        return t("uploadManager");
    }
  })();

  const phaseSubtitle = (() => {
    switch (phase) {
      case "enumerating":
        return t("enumeratingDetail", {
          count: (progress?.enumeratingFiles ?? 0).toLocaleString(locale),
          size: sizeToString(progress?.enumeratingBytes ?? 0),
        });
      case "preparing":
      case "transferring":
        return t("transfersInProgress", {
          count: Math.max(stats.transferringFiles, stats.activeFiles).toLocaleString(locale),
        });
      case "finalizing":
        return t("finalizingNote");
      case "completed":
        return t("allFilesUploadedSuccessfully");
      case "paused":
      case "completed_with_errors": {
        const attentionCount = Math.max(issueFiles, stats.canceledFiles);
        return t("filesRequireAttention", { count: attentionCount });
      }
      default:
        return "";
    }
  })();

  const statusIcon = (() => {
    switch (phase) {
      case "completed":
        return <CheckmarkCircle fontSize="small" sx={{ color: theme.palette.success.main, flexShrink: 0 }} />;
      case "completed_with_errors":
      case "paused":
        return <WarningOutlined fontSize="small" sx={{ color: theme.palette.warning.main, flexShrink: 0 }} />;
      case "finalizing":
      case "enumerating":
        return <CloudArrowIUp fontSize="small" sx={{ color: theme.palette.info.main, flexShrink: 0 }} />;
      default:
        return <ArrowCircleUpOutlined fontSize="small" sx={{ color: theme.palette.primary.main, flexShrink: 0 }} />;
    }
  })();

  const etaText =
    etaSeconds !== null && etaSeconds > 0 && networkSpeed > 0
      ? t("etaLeft", { eta: formatDuration(dayjs.duration(etaSeconds, "seconds")) })
      : "";

  const formatElapsed = (sec: number): string => {
    if (!Number.isFinite(sec) || sec < 1) {
      return t("elapsedLessThanSecond");
    }
    const total = Math.round(sec);
    const h = Math.floor(total / 3600);
    const m = Math.floor((total % 3600) / 60);
    const s = total % 60;
    if (h > 0) {
      return t("elapsedHourMinSec", { h, m: String(m).padStart(2, "0"), s: String(s).padStart(2, "0") });
    }
    if (m > 0) {
      return t("elapsedMinSec", { m, s: String(s).padStart(2, "0") });
    }
    return t("elapsedSec", { s });
  };

  const elapsedText = formatElapsed(elapsedSeconds);
  const effectivePeakSpeed = Math.max(peakSpeed, averageSpeed);

  const rightStatusText = (() => {
    if (networkSpeed > 0 && phase === "transferring") {
      return `${sizeToString(networkSpeed)}/s${etaText ? ` · ${etaText}` : ""}`;
    }
    if (allDedupSoFar) {
      return t("deduplicatedInstant");
    }
    if (isCompletedClean) {
      return t("transferFinished");
    }
    if (stats.failedFiles > 0 && stats.batchSettled) {
      return t("failedCount", { count: stats.failedFiles.toLocaleString(locale) });
    }
    if (stats.resumableFiles > 0 && stats.batchSettled) {
      return t("interruptedCount", { count: stats.resumableFiles.toLocaleString(locale) });
    }
    return "";
  })();

  const insetCardBg = theme.palette.mode === "dark" ? "rgba(0, 0, 0, 0.28)" : theme.palette.grey[100];
  const trackBg = theme.palette.mode === "dark" ? "rgba(255, 255, 255, 0.12)" : theme.palette.grey[200];

  const activeFilterFn = filters[filter] ?? filters.default;

  // Avoid showing an empty "No upload task." list when a prior session left
  // the Failed filter selected and the current batch has zero failed/interrupted files.
  useEffect(() => {
    if (filter === "failed" && issueFiles === 0 && stats.totalFiles > 0) {
      setFilter("default");
    }
  }, [filter, issueFiles, stats.totalFiles]);

  const list = useMemo(() => {
    const hasIssuesOrCanceled = stats.failedFiles > 0 || stats.resumableFiles > 0 || stats.canceledFiles > 0;
    let currentList: Base[];
    if (filter === "default" && sorter === "default" && !hasIssuesOrCanceled) {
      currentList = taskList;
    } else {
      const filtered = filter === "default" ? taskList : taskList.filter(activeFilterFn);
      if (hasIssuesOrCanceled) {
        // O(n) severity-first bucketing: failed -> interrupted -> canceled -> active -> finished,
        // preserving oldest/newest order within each bucket without O(n log n) sorting.
        const failed: Base[] = [];
        const resumable: Base[] = [];
        const canceled: Base[] = [];
        const active: Base[] = [];
        const finished: Base[] = [];
        const reverse = sorter === "reverse";
        const start = reverse ? filtered.length - 1 : 0;
        const end = reverse ? -1 : filtered.length;
        const step = reverse ? -1 : 1;
        for (let i = start; i !== end; i += step) {
          const u = filtered[i];
          if (u.status === Status.error) {
            failed.push(u);
          } else if (u.status === Status.resumable) {
            resumable.push(u);
          } else if (u.status === Status.canceled) {
            canceled.push(u);
          } else if (u.status === Status.finished) {
            finished.push(u);
          } else {
            active.push(u);
          }
        }
        currentList = failed.concat(resumable, canceled, active, finished);
      } else {
        currentList = [...filtered].sort(sorters[sorter]);
      }
    }
    if (currentList.length === 0) {
      return (
        <Box sx={{ py: 4, px: 2 }}>
          <Nothing size={0.45} top={24} primary={t("taskListEmpty")} />
          {stats.archivedFiles > 0 && (
            <Typography
              variant="caption"
              color="text.secondary"
              sx={{ display: "block", textAlign: "center", mt: 1 }}
            >
              {t("archivedTasksNote", { count: stats.archivedFiles.toLocaleString(locale) })}
            </Typography>
          )}
        </Box>
      );
    }

    const rowHeight = fullScreen ? 72 : 66;
    const boundedHeight = fullScreen ? "100%" : Math.min(Math.max(currentList.length * rowHeight, 180), 300);

    return (
      <Box sx={{ display: "flex", flexDirection: "column", height: fullScreen ? "100%" : "auto", minHeight: 0 }}>
        {stats.archivedFiles > 0 && (
          <Typography
            variant="caption"
            color="text.secondary"
            sx={{
              display: "block",
              flexShrink: 0,
              px: 2.5,
              py: 0.75,
              borderBottom: `1px solid ${theme.palette.divider}`,
              backgroundColor: theme.palette.background.default,
            }}
          >
            {t("archivedTasksNote", { count: stats.archivedFiles.toLocaleString(locale) })}
          </Typography>
        )}
        <Box sx={{ flex: fullScreen ? 1 : "none", minHeight: 0, width: "100%" }}>
          <Virtuoso
            style={{
              height: boundedHeight,
              maxHeight: fullScreen ? "100%" : 300,
              width: "100%",
            }}
            increaseViewportBy={180}
            data={currentList}
            itemContent={(_index, uploader) => (
              <UploadTask
                selectFile={selectFile}
                onClose={close}
                onCancel={onCancel}
                key={uploader.id}
                useAvgSpeed={useAvgSpeed}
                uploader={uploader}
                onRefresh={filter === "default" ? () => {} : () => setRefreshList((r) => !r)}
              />
            )}
          />
        </Box>
      </Box>
    );
  }, [
    taskList,
    useAvgSpeed,
    fullScreen,
    filter,
    sorter,
    refreshList,
    stats.archivedFiles,
    stats.failedFiles,
    stats.resumableFiles,
    stats.canceledFiles,
    t,
    locale,
    theme.palette.divider,
    theme.palette.background.default,
  ]);

  const filterOptions = [
    { key: "default", label: t("filterAll", { count: stats.totalFiles.toLocaleString(locale) }) },
    { key: "ongoing", label: t("filterActive", { count: stats.activeFiles.toLocaleString(locale) }) },
    { key: "failed", label: t("filterFailed", { count: issueFiles.toLocaleString(locale) }) },
  ];

  const handleSetFilter = (v: string) => {
    SessionManager.set(UserSettings.TaskFilter, v);
    setFilter(v);
  };

  const panelContent = (
    <>
      {/* Section 1: Header Bar */}
        <Stack
          direction="row"
          spacing={1}
          sx={{
            px: 2.5,
            py: 1.5,
            alignItems: "center",
            borderBottom: `1px solid ${theme.palette.divider}`,
            flexShrink: 0,
          }}
        >
          <CloudArrowIUp fontSize="small" sx={{ color: "text.secondary", flexShrink: 0 }} />
          <Typography variant="subtitle1" noWrap sx={{ flex: 1, fontWeight: 600, lineHeight: 1.25 }}>
            {t("uploadManager")}
          </Typography>
          <Stack direction="row" spacing={0.25} sx={{ alignItems: "center", flexShrink: 0 }}>
            {path && (
              <Tooltip title={t("addNewFiles")}>
                <IconButton size="small" color="inherit" onClick={() => selectFile(path ?? defaultPath)}>
                  <Add fontSize="small" />
                </IconButton>
              </Tooltip>
            )}
            <Tooltip title={t("moreActions")}>
              <IconButton size="small" color="inherit" onClick={handleActionClick}>
                <MoreHorizontal fontSize="small" />
              </IconButton>
            </Tooltip>
            {!fullScreen && (
              <Tooltip title={t("minimizePanel")}>
                <IconButton size="small" color="inherit" aria-label={t("minimizePanel")} onClick={onClose}>
                  <ExpandMoreRounded fontSize="small" />
                </IconButton>
              </Tooltip>
            )}
            <Tooltip title={stats.batchSettled ? t("dismissSummary") : t("hideTaskList")}>
              <IconButton
                size="small"
                color="inherit"
                aria-label={stats.batchSettled ? t("dismissSummary") : t("hideTaskList")}
                onClick={handleCloseButton}
              >
                <Dismiss fontSize="small" />
              </IconButton>
            </Tooltip>
          </Stack>
        </Stack>

        {/* Section 2: Aggregate Status & Breakdown */}
        {(isEnumerating || stats.totalFiles > 0) && (
          <Stack
            spacing={1.5}
            sx={{
              px: 2.5,
              py: 2,
              borderBottom: `1px solid ${theme.palette.divider}`,
              flexShrink: 0,
            }}
          >
            {/* Status Heading + Large Percentage */}
            <Stack direction="row" spacing={1.5} sx={{ alignItems: "flex-start", justifyContent: "space-between" }}>
              <Box sx={{ minWidth: 0, flex: 1 }}>
                <Stack direction="row" spacing={1} sx={{ alignItems: "center" }}>
                  {statusIcon}
                  <Typography variant="subtitle2" noWrap sx={{ fontWeight: 600 }}>
                    {phaseTitle}
                  </Typography>
                </Stack>
                {phaseSubtitle && (
                  <Typography variant="caption" color="text.secondary" sx={{ display: "block", mt: 0.25 }}>
                    {phaseSubtitle}
                  </Typography>
                )}
              </Box>
              {!isEnumerating && (
                <Typography
                  variant="h6"
                  sx={{
                    fontWeight: 700,
                    lineHeight: 1.15,
                    fontVariantNumeric: "tabular-nums",
                    color: hasIssues ? "warning.main" : "text.primary",
                    flexShrink: 0,
                  }}
                >
                  {displayPercent}
                </Typography>
              )}
            </Stack>

            {/* Progress Bar */}
            {isIndeterminate ? (
              <LinearProgress
                variant="indeterminate"
                color={phase === "enumerating" ? "info" : "primary"}
                sx={{ height: 6, borderRadius: 3 }}
              />
            ) : hasIssues && stats.batchSettled ? (
              <Box
                sx={{
                  display: "flex",
                  width: "100%",
                  height: 6,
                  borderRadius: 3,
                  overflow: "hidden",
                  backgroundColor: trackBg,
                }}
              >
                {succeededPct > 0 && (
                  <Box
                    sx={{
                      width: `${succeededPct}%`,
                      backgroundColor: theme.palette.success.main,
                      transition: "width .3s ease",
                    }}
                  />
                )}
                {issuePct > 0 && (
                  <Box
                    sx={{
                      width: `${issuePct}%`,
                      backgroundColor: theme.palette.warning.main,
                      transition: "width .3s ease",
                    }}
                  />
                )}
              </Box>
            ) : (
              <LinearProgress
                variant="determinate"
                value={isCompletedClean ? 100 : stats.percent}
                color={isCompletedClean ? "success" : isFinalizing ? "info" : hasIssues ? "warning" : "primary"}
                sx={{ height: 6, borderRadius: 3 }}
              />
            )}

            {/* Bytes & Speed / Status Row */}
            {!isEnumerating && (
              <Stack direction="row" spacing={1} sx={{ alignItems: "center", justifyContent: "space-between" }}>
                <Typography
                  variant="caption"
                  sx={{ fontWeight: 600, fontVariantNumeric: "tabular-nums", color: "text.primary" }}
                >
                  {`${sizeToString(stats.processedSize)} / ${sizeToString(stats.totalSize)}`}
                </Typography>
                {rightStatusText && (
                  <Typography
                    variant="caption"
                    color="text.secondary"
                    noWrap
                    sx={{ fontVariantNumeric: "tabular-nums" }}
                  >
                    {rightStatusText}
                  </Typography>
                )}
              </Stack>
            )}

            {/* 3-Column Summary Card */}
            {!isEnumerating && (
              <Box
                sx={{
                  display: "grid",
                  gridTemplateColumns: "repeat(3, minmax(0, 1fr))",
                  gap: 1.5,
                  px: 2,
                  py: 1.25,
                  borderRadius: 2,
                  backgroundColor: insetCardBg,
                }}
              >
                <Box>
                  <Typography variant="caption" color="text.secondary" sx={{ display: "block" }}>
                    {t("statCompleted")}
                  </Typography>
                  <Typography
                    variant="subtitle1"
                    sx={{ fontWeight: 700, fontVariantNumeric: "tabular-nums", lineHeight: 1.3 }}
                  >
                    <Box component="span" sx={{ color: "success.main" }}>
                      {stats.finishedFiles.toLocaleString(locale)}
                    </Box>
                    <Box component="span" sx={{ color: "text.secondary", fontWeight: 400, fontSize: "0.8rem" }}>
                      {` / ${nonCanceled.toLocaleString(locale)}`}
                    </Box>
                  </Typography>
                </Box>
                <Box>
                  <Typography variant="caption" color="text.secondary" sx={{ display: "block" }}>
                    {t("statRemaining")}
                  </Typography>
                  <Typography
                    variant="subtitle1"
                    sx={{ fontWeight: 700, fontVariantNumeric: "tabular-nums", lineHeight: 1.3 }}
                  >
                    {remainingFiles.toLocaleString(locale)}
                  </Typography>
                </Box>
                <Box>
                  <Typography variant="caption" color="text.secondary" sx={{ display: "block" }}>
                    {t("statFailed")}
                  </Typography>
                  <Typography
                    variant="subtitle1"
                    sx={{
                      fontWeight: 700,
                      fontVariantNumeric: "tabular-nums",
                      lineHeight: 1.3,
                      color: stats.failedFiles > 0 ? "warning.main" : "text.primary",
                    }}
                  >
                    {stats.failedFiles.toLocaleString(locale)}
                  </Typography>
                  {stats.canceledFiles > 0 && (
                    <Typography variant="caption" color="text.secondary" sx={{ display: "block", fontSize: "0.68rem" }}>
                      {t("canceledCount", { count: stats.canceledFiles.toLocaleString(locale) })}
                    </Typography>
                  )}
                </Box>
              </Box>
            )}

            {/* Completion Transfer Breakdown — Option 1: Compact 4-column strip */}
            {stats.batchSettled && !isEnumerating && (
              <Box
                sx={{
                  px: 1.5,
                  py: 1.25,
                  borderRadius: 2,
                  backgroundColor: insetCardBg,
                }}
              >
                <Box
                  sx={{
                    display: "grid",
                    gridTemplateColumns: "repeat(4, minmax(0, 1fr))",
                    gap: 1,
                    textAlign: "center",
                  }}
                >
                  <Stack spacing={0.25} sx={{ alignItems: "center", minWidth: 0 }}>
                    <ClockFilled sx={{ fontSize: 16, color: "text.secondary" }} />
                    <Typography
                      variant="caption"
                      sx={{ fontWeight: 700, fontVariantNumeric: "tabular-nums", color: "text.primary", lineHeight: 1.25 }}
                      noWrap
                    >
                      {elapsedText}
                    </Typography>
                    <Typography variant="caption" color="text.secondary" sx={{ fontSize: "0.7rem", lineHeight: 1.2 }} noWrap>
                      {t("statElapsedShort")}
                    </Typography>
                  </Stack>

                  <Stack spacing={0.25} sx={{ alignItems: "center", minWidth: 0 }}>
                    <SpeedOutlined sx={{ fontSize: 16, color: "text.secondary" }} />
                    <Typography
                      variant="caption"
                      sx={{ fontWeight: 700, fontVariantNumeric: "tabular-nums", color: "text.primary", lineHeight: 1.25 }}
                      noWrap
                    >
                      {averageSpeed > 0
                        ? `${sizeToString(averageSpeed)}/s`
                        : allDedupSoFar
                          ? t("deduplicatedInstant")
                          : "—"}
                    </Typography>
                    <Typography variant="caption" color="text.secondary" sx={{ fontSize: "0.7rem", lineHeight: 1.2 }} noWrap>
                      {t("statAvgShort")}
                    </Typography>
                  </Stack>

                  <Stack spacing={0.25} sx={{ alignItems: "center", minWidth: 0 }}>
                    <TrendingUpRounded sx={{ fontSize: 16, color: "text.secondary" }} />
                    <Typography
                      variant="caption"
                      sx={{ fontWeight: 700, fontVariantNumeric: "tabular-nums", color: "text.primary", lineHeight: 1.25 }}
                      noWrap
                    >
                      {effectivePeakSpeed > 0 ? `${sizeToString(effectivePeakSpeed)}/s` : "—"}
                    </Typography>
                    <Typography variant="caption" color="text.secondary" sx={{ fontSize: "0.7rem", lineHeight: 1.2 }} noWrap>
                      {t("statPeakShort")}
                    </Typography>
                  </Stack>

                  <Stack spacing={0.25} sx={{ alignItems: "center", minWidth: 0 }}>
                    <HardDriveOutlined sx={{ fontSize: 16, color: "text.secondary" }} />
                    <Typography
                      variant="caption"
                      sx={{ fontWeight: 700, fontVariantNumeric: "tabular-nums", color: "text.primary", lineHeight: 1.25 }}
                      noWrap
                    >
                      {sizeToString(stats.networkBytes > 0 ? stats.networkBytes : stats.succeededSize)}
                    </Typography>
                    <Typography variant="caption" color="text.secondary" sx={{ fontSize: "0.7rem", lineHeight: 1.2 }} noWrap>
                      {t("statTransferredShort")}
                    </Typography>
                  </Stack>
                </Box>
                {stats.rapidUploadedSize > 0 && (
                  <Tooltip title={t("deduplicatedTooltip")} arrow>
                    <Stack
                      direction="row"
                      spacing={0.5}
                      sx={{
                        alignItems: "center",
                        justifyContent: "center",
                        mt: 0.75,
                        cursor: "help",
                      }}
                    >
                      <Typography variant="caption" color="text.secondary" sx={{ fontSize: "0.7rem" }}>
                        {t("deduplicatedSummary", { size: sizeToString(stats.rapidUploadedSize) })}
                      </Typography>
                      <InfoOutlined sx={{ fontSize: 13, color: "text.secondary" }} />
                    </Stack>
                  </Tooltip>
                )}
              </Box>
            )}
          </Stack>
        )}

        {/* Section 3: Filter Pills */}
        {stats.totalFiles > 0 && (
          <Stack
            direction="row"
            spacing={0.75}
            sx={{
              px: 2.5,
              py: 1.25,
              borderBottom: `1px solid ${theme.palette.divider}`,
              flexShrink: 0,
              alignItems: "center",
            }}
          >
            {filterOptions.map((opt) => {
              const selected = filter === opt.key;
              return (
                <Button
                  key={opt.key}
                  size="small"
                  onClick={() => handleSetFilter(opt.key)}
                  sx={{
                    borderRadius: 5,
                    px: 1.5,
                    py: 0.4,
                    minWidth: 0,
                    fontSize: "0.78rem",
                    fontWeight: selected ? 600 : 500,
                    textTransform: "none",
                    color: selected ? "text.primary" : "text.secondary",
                    backgroundColor: selected ? theme.palette.action.selected : "transparent",
                    "&:hover": {
                      backgroundColor: selected ? theme.palette.action.selected : theme.palette.action.hover,
                    },
                  }}
                >
                  {opt.label}
                </Button>
              );
            })}
          </Stack>
        )}

        {/* Section 4: Virtualized Task List */}
        <Box sx={{ flex: 1, minHeight: 0, width: "100%", overflow: "hidden" }}>{list}</Box>

        {/* Section 5: Footer Bar */}
        {stats.totalFiles > 0 && (
          <Stack
            direction="row"
            spacing={1.5}
            sx={{
              px: 2.5,
              py: 1,
              borderTop: `1px solid ${theme.palette.divider}`,
              alignItems: "center",
              justifyContent: "space-between",
              flexShrink: 0,
            }}
          >
            <Tooltip
              title={stats.batchSettled && stats.failedFiles === 0 ? t("backgroundProcessingNote") : ""}
              disableHoverListener={!(stats.batchSettled && stats.failedFiles === 0)}
            >
              <Stack direction="row" spacing={0.75} sx={{ alignItems: "center", minWidth: 0, flex: 1 }}>
                <InfoOutlined sx={{ fontSize: 16, color: "text.secondary", flexShrink: 0, transform: "translateY(-1px)" }} />
                <Typography variant="caption" color="text.secondary" noWrap>
                  {stats.batchSettled
                    ? stats.failedFiles > 0
                      ? t("filesSafelyFinalized", { count: stats.finishedFiles.toLocaleString(locale) })
                      : t("filesFinalizedServerNote", { count: stats.finishedFiles.toLocaleString(locale) })
                    : t("uploadsContinueMinimized")}
                </Typography>
              </Stack>
            </Tooltip>
            <Box sx={{ flexShrink: 0 }}>
              {stats.batchSettled && stats.failedFiles > 0 ? (
                <Button
                  size="small"
                  variant="outlined"
                  color="warning"
                  onClick={onRetryFailed}
                  sx={{ textTransform: "none", fontWeight: 500 }}
                >
                  {t("retryFailedTasks")}
                </Button>
              ) : stats.batchSettled ? (
                <Button
                  size="small"
                  variant="outlined"
                  color="inherit"
                  onClick={onCleanFinished}
                  sx={{ textTransform: "none", fontWeight: 500, borderColor: theme.palette.divider }}
                >
                  {t("clearCompletedShort")}
                </Button>
              ) : (
                !fullScreen && (
                  <Button
                    size="small"
                    variant="outlined"
                    color="inherit"
                    onClick={onClose}
                    sx={{ textTransform: "none", fontWeight: 500, borderColor: theme.palette.divider }}
                  >
                    {t("minimizePanel")}
                  </Button>
                )
              )}
            </Box>
          </Stack>
        )}
    </>
  );

  return (
    <>
      <MoreActions
        onClose={handleActionClose}
        uploadManager={uploadManager}
        anchorEl={anchorEl}
        useAvgSpeed={useAvgSpeed}
        setUseAvgSpeed={(v) => {
          SessionManager.set(UserSettings.UseAvgSpeed, v);
          setUseAvgSpeed(v);
        }}
        filter={filter}
        sorter={sorter}
        setFilter={handleSetFilter}
        setSorter={(v) => {
          SessionManager.set(UserSettings.TaskSorter, v);
          setSorter(v);
        }}
        retryFailed={onRetryFailed}
        cleanFinished={onCleanFinished}
      />
      {fullScreen ? (
        <StyledDialog fullScreen open={open} onClose={close} TransitionComponent={Transition}>
          {panelContent}
        </StyledDialog>
      ) : (
        <Slide direction="up" in={open} mountOnEnter unmountOnExit>
          <Paper
            elevation={12}
            sx={{
              position: "fixed",
              right: 24,
              bottom: 24,
              width: 500,
              maxWidth: "calc(100vw - 32px)",
              maxHeight: "calc(100vh - 48px)",
              borderRadius: "12px",
              border: `1px solid ${theme.palette.divider}`,
              overflow: "hidden",
              display: "flex",
              flexDirection: "column",
              backgroundColor: theme.palette.background.paper,
              // Sit below MUI Modals/Dialogs (1300) so Delete, Rename, New Folder,
              // ContextMenu, and other popups open cleanly above the Upload manager.
              zIndex: theme.zIndex.modal - 10,
            }}
          >
            {panelContent}
          </Paper>
        </Slide>
      )}
    </>
  );
}
