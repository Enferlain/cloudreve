import React, { useEffect, useMemo, useState } from "react";
import {
  Accordion,
  AccordionDetails,
  AppBar,
  Box,
  Button,
  Chip,
  Dialog,
  DialogContent,
  IconButton,
  LinearProgress,
  Slide,
  SlideProps,
  Stack,
  styled,
  Toolbar,
  Tooltip,
  Typography,
} from "@mui/material";
import { useTheme } from "@mui/material/styles";
import useMediaQuery from "@mui/material/useMediaQuery";
import dayjs from "dayjs";
import UploadTask from "./UploadTask.tsx";
import MoreActions from "./MoreActions.js";
import { Virtuoso } from "react-virtuoso";
import UploadManager from "../core";
import Base, { Status } from "../core/uploader/base";
import { useTranslation } from "react-i18next";
import { useAppSelector } from "../../../redux/hooks.ts";
import { defaultPath } from "../../../hooks/useNavigation.tsx";
import SessionManager, { UserSettings } from "../../../session";
import Nothing from "../../Common/Nothing.tsx";
import Dismiss from "../../Icons/Dismiss.tsx";
import MoreHorizontal from "../../Icons/MoreHorizontal.tsx";
import Add from "../../Icons/Add.tsx";
import { ExpandMoreRounded } from "@mui/icons-material";
import { UploadProgressTotal } from "../../../redux/globalStateSlice.ts";
import { sizeToString } from "../../../util";
import { formatDuration } from "../../../util/datetime.ts";
import { UploadStats } from "../stats.ts";

const Transition = React.forwardRef(function Transition(props: SlideProps, ref) {
  return <Slide direction="up" ref={ref} {...props} />;
});

const StyledDialog = styled(Dialog)(({ fullScreen, theme }) => ({
  "& .MuiDialog-container": {
    alignItems: "flex-end",
    justifyContent: "flex-end",
  },
  "& .MuiDialog-paper": {
    border: `1px solid ${theme.palette.divider}`,
    overflow: "hidden",
    ...(fullScreen
      ? { width: "100%" }
      : {
          width: 520,
          maxWidth: "calc(100vw - 32px)",
        }),
  },
  ...(fullScreen
    ? {
        margin: 0,
        position: "fixed",
        inset: "-1!important",
      }
    : { top: "auto!important", left: "auto!important" }),
}));

const StyledDialogContent = styled(DialogContent)(({ theme }) => ({
  width: "100%",
  [theme.breakpoints.up("md")]: {
    minHeight: 300,
    maxHeight: "calc(100vh - 180px)",
  },
  padding: 0,
  paddingTop: "0!important",
}));

const CaretDownIcon = styled(ExpandMoreRounded, {
  shouldForwardProp: (prop) => prop !== "expanded",
})<{ expanded: boolean }>(({ theme, expanded }) => ({
  transform: `rotate(${expanded ? 0 : 180}deg)`,
  transition: theme.transitions.create("transform", {
    duration: theme.transitions.duration.shortest,
    easing: theme.transitions.easing.easeInOut,
  }),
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
  const { t } = useTranslation("application", { keyPrefix: "uploader" });
  const theme = useTheme();
  const fullScreen = useMediaQuery(theme.breakpoints.down("md"));
  const path = useAppSelector((state) => state.fileManager[0].pure_path);
  const [expanded, setExpanded] = useState(true);
  const [useAvgSpeed, setUseAvgSpeed] = useState<boolean>(SessionManager.getWithFallback(UserSettings.UseAvgSpeed) as boolean);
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
    } else {
      setExpanded(false);
    }
  };
  const handlePanelChange = (_event: unknown, isExpanded: boolean) => {
    setExpanded(isExpanded);
  };

  useEffect(() => {
    if (open) {
      setExpanded(true);
    }
  }, [open]);

  const stopPop = (func: (e: React.MouseEvent<HTMLElement>) => void) => (e: React.MouseEvent<HTMLElement>) => {
    e.stopPropagation();
    func(e);
  };

  const phase = stats.phase;
  const nonCanceled = Math.max(0, stats.totalFiles - stats.canceledFiles);
  const networkSpeed = progress?.networkSpeed ?? 0;
  const etaSeconds = progress?.etaSeconds ?? null;
  const isEnumerating = phase === "enumerating";
  const isFinalizing = phase === "finalizing";
  const isIndeterminate = isEnumerating || (phase === "preparing" && stats.processedSize === 0);
  const allDedupSoFar =
    stats.rapidUploadedFiles > 0 && stats.networkBytes === 0 && (phase === "completed" || phase === "finalizing");

  const phaseLabel = (() => {
    switch (phase) {
      case "enumerating":
        return t("phaseEnumerating");
      case "preparing":
        return t("phasePreparing");
      case "transferring":
        return t("phaseTransferring");
      case "finalizing":
        return t("phaseFinalizing");
      case "paused":
        return t("phasePaused");
      case "completed":
        return t("phaseCompleted");
      case "completed_with_errors":
        return t("phaseCompletedWithErrors");
      default:
        return "";
    }
  })();

  const barColor: "primary" | "info" | "success" | "warning" =
    phase === "completed"
      ? "success"
      : phase === "completed_with_errors" || phase === "paused" || stats.failedFiles > 0
        ? "warning"
        : phase === "finalizing" || phase === "enumerating"
          ? "info"
          : "primary";

  const etaText =
    etaSeconds !== null && etaSeconds > 0 && networkSpeed > 0
      ? t("etaLabel", { eta: formatDuration(dayjs.duration(etaSeconds, "seconds")) })
      : "";

  const list = useMemo(() => {
    const currentList =
      filter === "default" && sorter === "default" ? taskList : taskList.filter(filters[filter]).sort(sorters[sorter]);
    if (currentList.length === 0) {
      return (
        <Box sx={{ pb: 2 }}>
          <Nothing size={0.5} top={63} primary={t("taskListEmpty")} />
          {stats.archivedFiles > 0 && (
            <Typography
              variant="caption"
              color="text.secondary"
              sx={{ display: "block", textAlign: "center", px: 2, mt: 1 }}
            >
              {t("archivedTasksNote", { count: stats.archivedFiles.toLocaleString() })}
            </Typography>
          )}
        </Box>
      );
    }

    // Keep container height bounded even at 90k–300k items so the browser
    // never clamps a multi-million-pixel CSS height; Virtuoso scrolls inside.
    const rowHeight = fullScreen ? 72 : 66;
    const boundedHeight = fullScreen ? "100%" : Math.min(Math.max(currentList.length * rowHeight, 300), 640);

    return (
      <Box sx={{ display: "flex", flexDirection: "column", height: fullScreen ? "100%" : "auto", minHeight: 0 }}>
        {stats.archivedFiles > 0 && (
          <Typography
            variant="caption"
            color="text.secondary"
            sx={{
              display: "block",
              flexShrink: 0,
              px: 2,
              py: 0.75,
              borderBottom: `1px solid ${theme.palette.divider}`,
              backgroundColor: theme.palette.background.default,
            }}
          >
            {t("archivedTasksNote", { count: stats.archivedFiles.toLocaleString() })}
          </Typography>
        )}
        <Box sx={{ flex: fullScreen ? 1 : "none", minHeight: 0 }}>
          <Virtuoso
            style={{
              height: boundedHeight,
              maxHeight: fullScreen ? "100%" : "calc(100vh - 190px)",
              ...(fullScreen ? {} : { minHeight: 300 }),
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
  }, [taskList, useAvgSpeed, fullScreen, filter, sorter, refreshList, stats.archivedFiles, theme.palette.divider, theme.palette.background.default]);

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
        setFilter={(v) => {
          SessionManager.set(UserSettings.TaskFilter, v);
          setFilter(v);
        }}
        setSorter={(v) => {
          SessionManager.set(UserSettings.TaskSorter, v);
          setSorter(v);
        }}
        retryFailed={onRetryFailed}
        cleanFinished={onCleanFinished}
      />
      <StyledDialog
        fullScreen={fullScreen}
        open={open}
        onClose={close}
        TransitionComponent={Transition}
        disableEnforceFocus={!expanded}
        hideBackdrop={!expanded}
        disableScrollLock={!expanded}
        //disable elevation
      >
        <Accordion
          sx={
            fullScreen
              ? {
                  boxShadow: "none",
                  display: "flex",
                  flexDirection: "column",
                  height: "100%",
                  "& .MuiCollapse-root, & .MuiCollapse-wrapper, & .MuiCollapse-wrapperInner, & .MuiAccordion-region": {
                    display: "flex",
                    flexDirection: "column",
                    flex: 1,
                    minHeight: 0,
                  },
                }
              : undefined
          }
          expanded={expanded || fullScreen}
          onChange={handlePanelChange}
        >
          <AppBar
            color={"default"}
            onClick={() => setExpanded(!expanded)}
            sx={{
              boxShadow: "none",
              position: "relative",
              cursor: "pointer",
            }}
          >
            <Toolbar disableGutters sx={{ px: 1, minHeight: "48px!important", gap: 0.5 }}>
              <Tooltip title={t("hideTaskList")}>
                <IconButton color="inherit" size="small" onClick={stopPop(() => close(null, ""))} aria-label="Close">
                  <Dismiss fontSize={"small"} />
                </IconButton>
              </Tooltip>
              <Stack direction="row" spacing={1} sx={{ flex: 1, minWidth: 0, alignItems: "center", ml: 0.5 }}>
                <Typography
                  variant="subtitle1"
                  color="inherit"
                  noWrap
                  sx={{
                    fontWeight: theme.typography.h6.fontWeight,
                    lineHeight: 1.25,
                  }}
                >
                  {t("uploadTasks")}
                </Typography>
                {phaseLabel && (
                  <Chip
                    size="small"
                    label={phaseLabel}
                    color={barColor}
                    variant={stats.batchSettled ? "filled" : "outlined"}
                    sx={{ height: 20, fontSize: "0.7rem", flexShrink: 0 }}
                  />
                )}
              </Stack>
              <Stack direction="row" spacing={0.25} sx={{ alignItems: "center", flexShrink: 0 }}>
                <Tooltip title={t("moreActions")}>
                  <IconButton color="inherit" size="small" onClick={stopPop(handleActionClick)}>
                    <MoreHorizontal fontSize={"small"} />
                  </IconButton>
                </Tooltip>
                {path && (
                  <Tooltip title={t("addNewFiles")}>
                    <IconButton color="inherit" size="small" onClick={stopPop(() => selectFile(path ?? defaultPath))}>
                      <Add fontSize={"small"} />
                    </IconButton>
                  </Tooltip>
                )}
                {!fullScreen && (
                  <Tooltip title={t("toggleTaskList")}>
                    <IconButton color="inherit" size="small" onClick={stopPop(() => setExpanded(!expanded))}>
                      <CaretDownIcon expanded={expanded} fontSize="small" />
                    </IconButton>
                  </Tooltip>
                )}
              </Stack>
            </Toolbar>
            {(isEnumerating || stats.totalFiles > 0) && (
              <Stack spacing={0.5} sx={{ px: 2, pb: 1.25, pt: 0.25 }}>
                {isEnumerating ? (
                  <Typography variant="caption" color="text.secondary" noWrap>
                    {t("enumeratingDetail", {
                      count: (progress?.enumeratingFiles ?? 0).toLocaleString(),
                      size: sizeToString(progress?.enumeratingBytes ?? 0),
                    })}
                  </Typography>
                ) : (
                  <>
                    <Stack direction="row" spacing={1} sx={{ alignItems: "baseline", justifyContent: "space-between" }}>
                      <Typography
                        variant="caption"
                        color={stats.failedFiles > 0 ? "warning.main" : "text.secondary"}
                        noWrap
                        sx={{ fontVariantNumeric: "tabular-nums", fontWeight: 500, minWidth: 0 }}
                      >
                        {`${stats.percent.toFixed(1)}% · ${t("finalizedSummary", {
                          finished: stats.finishedFiles.toLocaleString(),
                          total: nonCanceled.toLocaleString(),
                        })} · ${sizeToString(stats.processedSize)} / ${sizeToString(stats.totalSize)}`}
                      </Typography>
                      {networkSpeed > 0 && phase === "transferring" && (
                        <Typography
                          variant="caption"
                          color="text.secondary"
                          noWrap
                          sx={{ fontVariantNumeric: "tabular-nums", flexShrink: 0 }}
                        >
                          {`${sizeToString(networkSpeed)}/s${etaText ? ` · ${etaText}` : ""}`}
                        </Typography>
                      )}
                    </Stack>

                    {(stats.failedFiles > 0 ||
                      stats.resumableFiles > 0 ||
                      stats.canceledFiles > 0 ||
                      allDedupSoFar ||
                      stats.rapidUploadedSize > 0) && (
                      <Stack direction="row" spacing={0.75} sx={{ alignItems: "center", flexWrap: "wrap", rowGap: 0.5 }}>
                        {stats.failedFiles > 0 && (
                          <Chip
                            size="small"
                            color="warning"
                            variant="outlined"
                            label={t("failedCount", { count: stats.failedFiles.toLocaleString() })}
                            sx={{ height: 20, fontSize: "0.7rem" }}
                          />
                        )}
                        {stats.resumableFiles > 0 && (
                          <Chip
                            size="small"
                            color="secondary"
                            variant="outlined"
                            label={t("interruptedCount", { count: stats.resumableFiles.toLocaleString() })}
                            sx={{ height: 20, fontSize: "0.7rem" }}
                          />
                        )}
                        {stats.canceledFiles > 0 && (
                          <Chip
                            size="small"
                            variant="outlined"
                            label={t("canceledCount", { count: stats.canceledFiles.toLocaleString() })}
                            sx={{ height: 20, fontSize: "0.7rem" }}
                          />
                        )}
                        {allDedupSoFar ? (
                          <Typography variant="caption" color="info.main">
                            {t("deduplicatedInstant")}
                          </Typography>
                        ) : (
                          stats.rapidUploadedSize > 0 && (
                            <Typography variant="caption" color="text.secondary">
                              {t("deduplicatedSummary", { size: sizeToString(stats.rapidUploadedSize) })}
                            </Typography>
                          )
                        )}
                      </Stack>
                    )}

                    {(stats.batchSettled || isFinalizing) && (
                      <Stack
                        direction="row"
                        spacing={1}
                        sx={{ alignItems: "center", justifyContent: "space-between", pt: 0.25 }}
                      >
                        <Typography variant="caption" color="text.secondary" sx={{ lineHeight: 1.35, flex: 1 }}>
                          {stats.batchSettled ? t("backgroundProcessingNote") : t("finalizingNote")}
                        </Typography>
                        {stats.batchSettled && (
                          <Stack direction="row" spacing={0.5} sx={{ flexShrink: 0, alignItems: "center" }}>
                            {stats.failedFiles > 0 && (
                              <Button
                                size="small"
                                variant="outlined"
                                color="warning"
                                onClick={stopPop(onRetryFailed)}
                                sx={{ py: 0.25, px: 1, minWidth: 0, fontSize: "0.72rem", textTransform: "none" }}
                              >
                                {t("retry")}
                              </Button>
                            )}
                            {!progress?.summaryDismissed && (
                              <Button
                                size="small"
                                variant="text"
                                color="inherit"
                                onClick={stopPop(onDismissSummary)}
                                sx={{ py: 0.25, px: 0.75, minWidth: 0, fontSize: "0.72rem", textTransform: "none" }}
                              >
                                {t("dismissSummary")}
                              </Button>
                            )}
                          </Stack>
                        )}
                      </Stack>
                    )}
                  </>
                )}
              </Stack>
            )}
            {(stats.totalFiles > 0 || isEnumerating) && (
              <LinearProgress
                variant={isIndeterminate ? "indeterminate" : "determinate"}
                value={isIndeterminate ? undefined : stats.percent}
                color={barColor}
                sx={{ height: 3 }}
              />
            )}
          </AppBar>
          <AccordionDetails sx={{ p: 0, flex: fullScreen ? 1 : "none", minHeight: 0, display: fullScreen ? "flex" : "block", flexDirection: "column" }}>
            <StyledDialogContent sx={fullScreen ? { flex: 1, minHeight: 0, display: "flex", flexDirection: "column" } : undefined}>
              {list}
            </StyledDialogContent>
          </AccordionDetails>
        </Accordion>
      </StyledDialog>
    </>
  );
}
