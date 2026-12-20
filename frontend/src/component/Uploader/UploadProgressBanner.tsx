import {
  Box,
  Button,
  Chip,
  IconButton,
  LinearProgress,
  Paper,
  Stack,
  Tooltip,
  Typography,
  useMediaQuery,
  useTheme,
} from "@mui/material";
import dayjs from "dayjs";
import { useTranslation } from "react-i18next";
import { UploadProgressTotal } from "../../redux/globalStateSlice.ts";
import { sizeToString } from "../../util";
import { formatDuration } from "../../util/datetime.ts";
import ArrowClockwise from "../Icons/ArrowClockwise.tsx";
import CheckmarkCircleFilled from "../Icons/CheckmarkCircleFilled.tsx";
import Dismiss from "../Icons/Dismiss.tsx";
import Warning from "../Icons/Warning.tsx";

export interface UploadProgressBannerProps {
  progress?: UploadProgressTotal;
  open: boolean;
  onOpenTaskList: () => void;
  onDismissSummary: () => void;
  onRetryFailed?: () => void;
}

export default function UploadProgressBanner({
  progress,
  open,
  onOpenTaskList,
  onDismissSummary,
  onRetryFailed,
}: UploadProgressBannerProps) {
  const { t } = useTranslation("application", { keyPrefix: "uploader" });
  const theme = useTheme();
  const isMobile = useMediaQuery(theme.breakpoints.down("sm"));

  if (!open || !progress) {
    return null;
  }

  const phase = progress.phase ?? "idle";
  if (phase === "idle") {
    return null;
  }

  const totalFiles = progress.totalFiles ?? 0;
  const finishedFiles = progress.finishedFiles ?? 0;
  const failedFiles = progress.failedFiles ?? 0;
  const canceledFiles = progress.canceledFiles ?? 0;
  const resumableFiles = progress.resumableFiles ?? 0;
  const nonCanceled = Math.max(0, totalFiles - canceledFiles);
  const percent = Math.min(100, Math.max(0, progress.percent ?? 0));
  const rapidUploadedSize = progress.rapidUploadedSize ?? 0;
  const rapidUploadedFiles = progress.rapidUploadedFiles ?? 0;
  const networkSpeed = progress.networkSpeed ?? 0;
  const etaSeconds = progress.etaSeconds ?? null;
  const batchSettled = !!progress.batchSettled;
  const isEnumerating = phase === "enumerating";
  const isFinalizing = phase === "finalizing";
  const isIndeterminate = isEnumerating || (phase === "preparing" && progress.processedSize === 0);

  let phaseLabel = t("phaseTransferring");
  let barColor: "primary" | "info" | "success" | "warning" = "primary";
  let statusIcon = null;

  switch (phase) {
    case "enumerating":
      phaseLabel = t("phaseEnumerating");
      barColor = "info";
      break;
    case "preparing":
      phaseLabel = t("phasePreparing");
      barColor = "primary";
      break;
    case "transferring":
      phaseLabel = t("phaseTransferring");
      barColor = failedFiles > 0 ? "warning" : "primary";
      break;
    case "finalizing":
      phaseLabel = t("phaseFinalizing");
      barColor = "info";
      break;
    case "paused":
      phaseLabel = t("phasePaused");
      barColor = "warning";
      statusIcon = <Warning fontSize="small" sx={{ color: theme.palette.warning.main, flexShrink: 0 }} />;
      break;
    case "completed":
      phaseLabel = t("phaseCompleted");
      barColor = "success";
      statusIcon = <CheckmarkCircleFilled fontSize="small" sx={{ color: theme.palette.success.main, flexShrink: 0 }} />;
      break;
    case "completed_with_errors":
      phaseLabel = t("phaseCompletedWithErrors");
      barColor = "warning";
      statusIcon = <Warning fontSize="small" sx={{ color: theme.palette.warning.main, flexShrink: 0 }} />;
      break;
    default:
      break;
  }

  const etaText =
    etaSeconds !== null && etaSeconds > 0 && networkSpeed > 0
      ? t("etaLabel", { eta: formatDuration(dayjs.duration(etaSeconds, "seconds")) })
      : "";

  const allDedupSoFar =
    rapidUploadedFiles > 0 && (progress.networkBytes ?? 0) === 0 && (phase === "completed" || phase === "finalizing");

  return (
    <Paper
      elevation={6}
      role="status"
      aria-live="polite"
      onClick={onOpenTaskList}
      sx={{
        position: "fixed",
        right: isMobile ? 12 : 24,
        left: isMobile ? 12 : "auto",
        bottom: isMobile ? 12 : 24,
        width: isMobile ? "auto" : 360,
        maxWidth: "calc(100vw - 24px)",
        p: 1.5,
        border: `1px solid ${theme.palette.divider}`,
        borderRadius: 2,
        cursor: "pointer",
        zIndex: theme.zIndex.modal - 10,
        backgroundColor: theme.palette.background.paper,
      }}
    >
      <Stack spacing={0.75}>
        <Stack direction="row" spacing={1} sx={{ alignItems: "center", minWidth: 0 }}>
          {statusIcon}
          <Typography
            variant="subtitle2"
            noWrap
            sx={{
              flex: 1,
              fontWeight: 600,
              color:
                phase === "completed"
                  ? "success.main"
                  : phase === "completed_with_errors" || phase === "paused"
                    ? "warning.main"
                    : "text.primary",
            }}
          >
            {phaseLabel}
          </Typography>
          {!isEnumerating && (
            <Typography variant="caption" color="text.secondary" sx={{ fontVariantNumeric: "tabular-nums" }}>
              {`${percent.toFixed(1)}%`}
            </Typography>
          )}
          {batchSettled && (
            <Tooltip title={t("dismissSummary")}>
              <IconButton
                size="small"
                aria-label={t("dismissSummary")}
                onClick={(e) => {
                  e.stopPropagation();
                  onDismissSummary();
                }}
              >
                <Dismiss fontSize="small" />
              </IconButton>
            </Tooltip>
          )}
        </Stack>

        <LinearProgress
          variant={isIndeterminate ? "indeterminate" : "determinate"}
          value={isIndeterminate ? undefined : percent}
          color={barColor}
          sx={{ height: 6, borderRadius: 3 }}
        />

        {isEnumerating ? (
          <Typography variant="caption" color="text.secondary" noWrap>
            {t("enumeratingDetail", {
              count: (progress.enumeratingFiles ?? 0).toLocaleString(),
              size: sizeToString(progress.enumeratingBytes ?? 0),
            })}
          </Typography>
        ) : (
          <Stack direction="row" spacing={1} sx={{ alignItems: "center", justifyContent: "space-between" }}>
            <Typography variant="caption" color="text.secondary" noWrap sx={{ fontVariantNumeric: "tabular-nums" }}>
              {`${t("finalizedSummary", {
                finished: finishedFiles.toLocaleString(),
                total: nonCanceled.toLocaleString(),
              })} · ${sizeToString(progress.processedSize)} / ${sizeToString(progress.totalSize)}`}
            </Typography>
          </Stack>
        )}

        {!isEnumerating && (networkSpeed > 0 || allDedupSoFar || rapidUploadedSize > 0) && (
          <Stack direction="row" spacing={1} sx={{ alignItems: "center", flexWrap: "wrap" }}>
            {networkSpeed > 0 && phase === "transferring" && (
              <Typography variant="caption" color="text.secondary" sx={{ fontVariantNumeric: "tabular-nums" }}>
                {`${sizeToString(networkSpeed)}/s${etaText ? ` · ${etaText}` : ""}`}
              </Typography>
            )}
            {allDedupSoFar ? (
              <Typography variant="caption" color="info.main">
                {t("deduplicatedInstant")}
              </Typography>
            ) : (
              rapidUploadedSize > 0 && (
                <Typography variant="caption" color="text.secondary">
                  {t("deduplicatedSummary", { size: sizeToString(rapidUploadedSize) })}
                </Typography>
              )
            )}
          </Stack>
        )}

        {(failedFiles > 0 || resumableFiles > 0 || canceledFiles > 0) && (
          <Stack direction="row" spacing={0.5} sx={{ alignItems: "center", flexWrap: "wrap", rowGap: 0.5 }}>
            {failedFiles > 0 && (
              <Chip
                size="small"
                color="warning"
                variant="outlined"
                label={t("failedCount", { count: failedFiles.toLocaleString() })}
                sx={{ height: 20 }}
              />
            )}
            {resumableFiles > 0 && (
              <Chip
                size="small"
                color="secondary"
                variant="outlined"
                label={t("interruptedCount", { count: resumableFiles.toLocaleString() })}
                sx={{ height: 20 }}
              />
            )}
            {canceledFiles > 0 && (
              <Chip
                size="small"
                variant="outlined"
                label={t("canceledCount", { count: canceledFiles.toLocaleString() })}
                sx={{ height: 20 }}
              />
            )}
          </Stack>
        )}

        {(batchSettled || isFinalizing) && (
          <Typography variant="caption" color="text.secondary" sx={{ lineHeight: 1.3 }}>
            {batchSettled ? t("backgroundProcessingNote") : t("finalizingNote")}
          </Typography>
        )}

        {batchSettled && failedFiles > 0 && onRetryFailed && (
          <Box sx={{ display: "flex", justifyContent: "flex-end", pt: 0.25 }}>
            <Button
              size="small"
              color="warning"
              startIcon={<ArrowClockwise fontSize="small" />}
              onClick={(e) => {
                e.stopPropagation();
                onRetryFailed();
              }}
            >
              {t("retryFailedTasks")}
            </Button>
          </Box>
        )}
      </Stack>
    </Paper>
  );
}
