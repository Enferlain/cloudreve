import { Badge, Box, CircularProgress, IconButton, Tooltip } from "@mui/material";
import { useCallback } from "react";
import { useTranslation } from "react-i18next";
import { openUploadTaskList } from "../../redux/globalStateSlice.ts";
import { useAppDispatch, useAppSelector } from "../../redux/hooks.ts";
import { sizeToString } from "../../util";
import UploadFilled from "../Icons/UploadFilled.tsx";

export const TaskListIconButton = () => {
  const dispatch = useAppDispatch();
  const { t, i18n } = useTranslation();
  const locale = i18n.language || undefined;
  const queued = useAppSelector((state) => state.globalState.uploadTaskCount ?? 0);
  const progress = useAppSelector((state) => state.globalState.uploadProgress);

  const openList = useCallback(() => {
    dispatch(openUploadTaskList());
  }, [dispatch]);

  const hasVisibleSummary = !!progress?.batchSettled && !progress?.summaryDismissed;
  const isEnumerating = progress?.phase === "enumerating";

  if (!queued && !hasVisibleSummary && !isEnumerating) {
    return null;
  }

  const percent = Math.min(100, Math.max(0, progress?.percent ?? 0));
  const phase = progress?.phase ?? "idle";
  const ringColor =
    phase === "completed"
      ? "success"
      : phase === "completed_with_errors" || phase === "paused" || (progress?.failedFiles ?? 0) > 0
        ? "warning"
        : phase === "finalizing" || phase === "enumerating"
          ? "info"
          : "primary";

  const tooltipLines: string[] = [t("uploader.uploadList")];
  if (progress && progress.phase !== "idle") {
    if (isEnumerating) {
      tooltipLines.push(
        t("uploader.enumeratingDetail", {
          count: (progress.enumeratingFiles ?? 0).toLocaleString(locale),
          size: sizeToString(progress.enumeratingBytes ?? 0),
        }),
      );
    } else {
      const nonCanceled = Math.max(0, (progress.totalFiles ?? 0) - (progress.canceledFiles ?? 0));
      const finished = progress.finishedFiles ?? 0;
      const displayPct =
        phase !== "completed" && nonCanceled > 0 && finished < nonCanceled && percent >= 99.95 ? 99.9 : percent;
      tooltipLines.push(
        `${displayPct.toFixed(1)}% · ${finished.toLocaleString(locale)}/${nonCanceled.toLocaleString(locale)} · ${sizeToString(progress.processedSize)} / ${sizeToString(progress.totalSize)}`,
      );
      if ((progress.networkSpeed ?? 0) > 0 && phase === "transferring") {
        tooltipLines.push(`${sizeToString(progress.networkSpeed ?? 0)}/s`);
      }
    }
  }

  return (
    <Box sx={{ position: "relative", display: "inline-flex", alignItems: "center" }}>
      <Tooltip title={tooltipLines.join(" — ")} enterDelay={0}>
        <IconButton onClick={openList} size="large" aria-label={t("uploader.uploadList")}>
          {phase !== "idle" && (
            <CircularProgress
              variant={isEnumerating ? "indeterminate" : "determinate"}
              value={isEnumerating ? undefined : percent}
              size={36}
              thickness={2.5}
              color={ringColor}
              sx={{ position: "absolute", pointerEvents: "none" }}
            />
          )}
          <Badge
            sx={{ fontSize: (theme) => theme.typography.body2.fontSize }}
            badgeContent={queued > 0 ? queued : undefined}
            color={(progress?.failedFiles ?? 0) > 0 ? "warning" : "secondary"}
            max={999}
          >
            <UploadFilled />
          </Badge>
        </IconButton>
      </Tooltip>
    </Box>
  );
};
