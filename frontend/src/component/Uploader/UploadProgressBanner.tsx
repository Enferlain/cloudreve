import {
  ArrowCircleUpOutlined,
  ExpandLessRounded,
} from "@mui/icons-material";
import {
  Box,
  Button,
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
import CheckmarkCircle from "../Icons/CheckmarkCircle.tsx";
import CloudArrowIUp from "../Icons/CloudArrowIUp.tsx";
import Dismiss from "../Icons/Dismiss.tsx";
import WarningOutlined from "../Icons/WarningOutlined.tsx";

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
  const { t, i18n } = useTranslation("application", { keyPrefix: "uploader" });
  const locale = i18n.language || undefined;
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
  const succeededSize = progress.succeededSize ?? 0;
  const totalSize = progress.totalSize ?? 0;
  const rapidUploadedSize = progress.rapidUploadedSize ?? 0;
  const rapidUploadedFiles = progress.rapidUploadedFiles ?? 0;
  const networkSpeed = progress.networkSpeed ?? 0;
  const averageSpeed = progress.averageSpeed ?? 0;
  const elapsedSeconds = progress.elapsedSeconds ?? 0;
  const etaSeconds = progress.etaSeconds ?? null;
  const batchSettled = !!progress.batchSettled;
  const isEnumerating = phase === "enumerating";
  const isCompletedClean = phase === "completed";
  const displayPercent =
    !isCompletedClean && nonCanceled > 0 && finishedFiles < nonCanceled && Math.round(percent) >= 100
      ? 99
      : Math.round(percent);
  const hasIssues = phase === "completed_with_errors" || phase === "paused" || failedFiles > 0;
  const isIndeterminate = isEnumerating || (phase === "preparing" && progress.processedSize === 0);

  const succeededPct =
    totalSize > 0
      ? Math.min(100, Math.max(0, (succeededSize / totalSize) * 100))
      : nonCanceled > 0
        ? (finishedFiles / nonCanceled) * 100
        : 0;
  const issuePct = hasIssues && batchSettled ? Math.max(0, 100 - succeededPct) : 0;

  let phaseLabel = t("uploadingFiles");
  let titleColor = "text.primary";
  let statusIcon = <CloudArrowIUp fontSize="small" sx={{ color: theme.palette.primary.main, flexShrink: 0 }} />;

  switch (phase) {
    case "enumerating":
      phaseLabel = t("phaseEnumerating");
      statusIcon = <CloudArrowIUp fontSize="small" sx={{ color: theme.palette.info.main, flexShrink: 0 }} />;
      break;
    case "preparing":
      phaseLabel = t("phasePreparing");
      break;
    case "transferring":
      phaseLabel = t("uploadingFiles");
      statusIcon = <ArrowCircleUpOutlined fontSize="small" sx={{ color: theme.palette.primary.main, flexShrink: 0 }} />;
      break;
    case "finalizing":
      phaseLabel = t("phaseFinalizing");
      statusIcon = <CloudArrowIUp fontSize="small" sx={{ color: theme.palette.info.main, flexShrink: 0 }} />;
      break;
    case "paused":
      phaseLabel = t("phasePaused");
      titleColor = "warning.main";
      statusIcon = <WarningOutlined fontSize="small" sx={{ color: theme.palette.warning.main, flexShrink: 0 }} />;
      break;
    case "completed":
      phaseLabel = t("phaseCompleted");
      statusIcon = <CheckmarkCircle fontSize="small" sx={{ color: theme.palette.success.main, flexShrink: 0 }} />;
      break;
    case "completed_with_errors":
      phaseLabel = t("phaseCompletedWithErrors");
      titleColor = "warning.main";
      statusIcon = <WarningOutlined fontSize="small" sx={{ color: theme.palette.warning.main, flexShrink: 0 }} />;
      break;
    default:
      break;
  }

  const etaText =
    etaSeconds !== null && etaSeconds > 0 && networkSpeed > 0
      ? t("etaRemaining", { eta: formatDuration(dayjs.duration(etaSeconds, "seconds")) })
      : "";

  const allDedupSoFar =
    rapidUploadedFiles > 0 && (progress.networkBytes ?? 0) === 0 && (phase === "completed" || phase === "finalizing");

  const formatElapsedShort = (sec: number): string => {
    if (!Number.isFinite(sec) || sec < 1) {
      return t("elapsedLessThanSecond");
    }
    const total = Math.round(sec);
    const h = Math.floor(total / 3600);
    const m = Math.floor((total % 3600) / 60);
    const s = total % 60;
    if (h > 0) {
      return t("elapsedHourMin", { h, m: String(m).padStart(2, "0") });
    }
    if (m > 0) {
      return t("elapsedMinSec", { m, s: String(s).padStart(2, "0") });
    }
    return t("elapsedSec", { s });
  };

  const settledMetaText = (() => {
    const parts: string[] = [];
    if (elapsedSeconds > 0 || batchSettled) {
      parts.push(formatElapsedShort(elapsedSeconds));
    }
    if (averageSpeed > 0) {
      parts.push(`${sizeToString(averageSpeed)}/s`);
    } else if (allDedupSoFar) {
      parts.push(t("deduplicatedInstant"));
    }
    return parts.join(" · ");
  })();

  const surfaceBg =
    theme.palette.mode === "dark" ? theme.palette.background.paper : theme.palette.background.paper;
  const trackBg = theme.palette.mode === "dark" ? "rgba(255,255,255,0.12)" : theme.palette.grey[200];

  return (
    <Paper
      elevation={8}
      role="status"
      aria-live="polite"
      onClick={onOpenTaskList}
      sx={{
        position: "fixed",
        right: isMobile ? 12 : 24,
        left: isMobile ? 12 : "auto",
        bottom: isMobile ? 12 : 24,
        width: isMobile ? "auto" : 400,
        maxWidth: "calc(100vw - 24px)",
        px: 2,
        py: 1.5,
        border: `1px solid ${theme.palette.divider}`,
        borderRadius: "12px",
        cursor: "pointer",
        zIndex: theme.zIndex.modal - 10,
        backgroundColor: surfaceBg,
        transition: theme.transitions.create(["box-shadow", "border-color"], {
          duration: theme.transitions.duration.shorter,
        }),
        "&:hover": {
          borderColor: theme.palette.text.disabled,
        },
      }}
    >
      <Stack spacing={1}>
        {/* Top Row: icon + title | percentage + expand + dismiss */}
        <Stack direction="row" spacing={1} sx={{ alignItems: "center", minWidth: 0 }}>
          {statusIcon}
          <Typography
            variant="subtitle2"
            noWrap
            sx={{
              flex: 1,
              fontWeight: 600,
              color: titleColor,
              lineHeight: 1.3,
            }}
          >
            {phaseLabel}
          </Typography>
          {!isEnumerating && !isCompletedClean && (
            <Typography
              variant="subtitle2"
              sx={{
                fontWeight: 600,
                fontVariantNumeric: "tabular-nums",
                color: hasIssues ? "warning.main" : "text.primary",
              }}
            >
              {`${displayPercent}%`}
            </Typography>
          )}
          <Stack direction="row" spacing={0.25} sx={{ alignItems: "center", flexShrink: 0 }}>
            {!batchSettled && (
              <Tooltip title={t("expandDetails")}>
                <IconButton
                  size="small"
                  aria-label={t("expandDetails")}
                  onClick={(e) => {
                    e.stopPropagation();
                    onOpenTaskList();
                  }}
                  sx={{ p: 0.5 }}
                >
                  <ExpandLessRounded fontSize="small" />
                </IconButton>
              </Tooltip>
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
                  sx={{ p: 0.5 }}
                >
                  <Dismiss fontSize="small" />
                </IconButton>
              </Tooltip>
            )}
          </Stack>
        </Stack>

        {/* Progress Bar (segmented green+orange on partial failure) */}
        {isIndeterminate ? (
          <LinearProgress
            variant="indeterminate"
            color={phase === "enumerating" ? "info" : "primary"}
            sx={{ height: 6, borderRadius: 3 }}
          />
        ) : hasIssues && batchSettled ? (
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
            value={isCompletedClean ? 100 : percent}
            color={isCompletedClean ? "success" : phase === "finalizing" ? "info" : hasIssues ? "warning" : "primary"}
            sx={{ height: 6, borderRadius: 3 }}
          />
        )}

        {/* Bottom Details */}
        {isEnumerating ? (
          <Typography variant="caption" color="text.secondary" noWrap>
            {t("enumeratingDetail", {
              count: (progress.enumeratingFiles ?? 0).toLocaleString(locale),
              size: sizeToString(progress.enumeratingBytes ?? 0),
            })}
          </Typography>
        ) : isCompletedClean ? (
          <Stack spacing={0.35}>
            <Stack direction="row" spacing={1} sx={{ alignItems: "center", justifyContent: "space-between" }}>
              <Typography variant="caption" color="text.secondary" noWrap sx={{ fontVariantNumeric: "tabular-nums" }}>
                {t("filesUploadedCompact", {
                  count: finishedFiles.toLocaleString(locale),
                  size: sizeToString(progress.succeededSize ?? progress.totalSize),
                })}
              </Typography>
              {settledMetaText &&
                (allDedupSoFar ? (
                  <Tooltip title={t("deduplicatedTooltip")} arrow>
                    <Typography
                      variant="caption"
                      color="text.secondary"
                      noWrap
                      sx={{ fontVariantNumeric: "tabular-nums", flexShrink: 0, cursor: "help" }}
                    >
                      {settledMetaText}
                    </Typography>
                  </Tooltip>
                ) : (
                  <Typography
                    variant="caption"
                    color="text.secondary"
                    noWrap
                    sx={{ fontVariantNumeric: "tabular-nums", flexShrink: 0 }}
                  >
                    {settledMetaText}
                  </Typography>
                ))}
            </Stack>
            {!allDedupSoFar && rapidUploadedSize > 0 && (
              <Tooltip title={t("deduplicatedTooltip")} arrow>
                <Typography
                  variant="caption"
                  color="text.secondary"
                  noWrap
                  sx={{ fontVariantNumeric: "tabular-nums", cursor: "help", alignSelf: "flex-start" }}
                >
                  {t("deduplicatedSummary", { size: sizeToString(rapidUploadedSize) })}
                </Typography>
              </Tooltip>
            )}
          </Stack>
        ) : (
          <Stack spacing={0.35}>
            <Stack direction="row" spacing={1} sx={{ alignItems: "center", justifyContent: "space-between" }}>
              <Typography variant="caption" color="text.secondary" noWrap sx={{ fontVariantNumeric: "tabular-nums" }}>
                {t("filesOfTotal", {
                  finished: finishedFiles.toLocaleString(locale),
                  total: nonCanceled.toLocaleString(locale),
                })}
                {failedFiles > 0 ? ` · ${t("failedCount", { count: failedFiles.toLocaleString(locale) })}` : ""}
                {resumableFiles > 0 ? ` · ${t("interruptedCount", { count: resumableFiles.toLocaleString(locale) })}` : ""}
              </Typography>
              <Typography variant="caption" color="text.secondary" noWrap sx={{ fontVariantNumeric: "tabular-nums" }}>
                {`${sizeToString(progress.processedSize)} / ${sizeToString(progress.totalSize)}`}
              </Typography>
            </Stack>

            {((networkSpeed > 0 && phase === "transferring") ||
              allDedupSoFar ||
              rapidUploadedSize > 0 ||
              canceledFiles > 0 ||
              (batchSettled && failedFiles > 0 && !!onRetryFailed)) && (
              <Stack direction="row" spacing={1} sx={{ alignItems: "center", justifyContent: "space-between" }}>
                {!(networkSpeed > 0 && phase === "transferring") && (allDedupSoFar || rapidUploadedSize > 0) ? (
                  <Tooltip title={t("deduplicatedTooltip")} arrow>
                    <Typography
                      variant="caption"
                      color="text.secondary"
                      noWrap
                      sx={{ fontVariantNumeric: "tabular-nums", cursor: "help" }}
                    >
                      {allDedupSoFar
                        ? t("deduplicatedInstant")
                        : t("deduplicatedSummary", { size: sizeToString(rapidUploadedSize) })}
                    </Typography>
                  </Tooltip>
                ) : (
                  <Typography variant="caption" color="text.secondary" noWrap sx={{ fontVariantNumeric: "tabular-nums" }}>
                    {networkSpeed > 0 && phase === "transferring"
                      ? `${sizeToString(networkSpeed)}/s`
                      : canceledFiles > 0
                        ? t("canceledCount", { count: canceledFiles.toLocaleString(locale) })
                        : batchSettled
                          ? settledMetaText
                          : ""}
                  </Typography>
                )}
                {batchSettled && failedFiles > 0 && onRetryFailed ? (
                  <Button
                    size="small"
                    variant="text"
                    color="warning"
                    onClick={(e) => {
                      e.stopPropagation();
                      onRetryFailed();
                    }}
                    sx={{
                      p: 0,
                      minWidth: 0,
                      fontSize: "0.75rem",
                      fontWeight: 600,
                      textTransform: "none",
                      "&:hover": { backgroundColor: "transparent", textDecoration: "underline" },
                    }}
                  >
                    {t("retryFailedTasks")}
                  </Button>
                ) : (
                  etaText && (
                    <Typography variant="caption" color="text.secondary" noWrap sx={{ fontVariantNumeric: "tabular-nums" }}>
                      {etaText}
                    </Typography>
                  )
                )}
              </Stack>
            )}
          </Stack>
        )}
      </Stack>
    </Paper>
  );
}
