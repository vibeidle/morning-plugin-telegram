import { ApiError, extractErrorCode, isPlainObject } from "@/bridge/api";

export const TRANSIENT_RETRY_MAX_COUNT = 4;
const TRANSIENT_RETRY_DELAYS_MS = [500, 1000, 2000, 2000] as const;

const EXCLUDED_RETRY_CODES = new Set<string>([
  "flood_wait",
  "channel.action_required",
  "auth_expired",
  "frozen",
  "webhook_conflict",
  "proxy_error",
]);

const ALLOWED_TRANSIENT_CODES = new Set<string>([
  "common.unavailable",
  "common.upstream_error",
  "common.upstream_timeout",
  "channel.offline",
]);

function collectCandidateCodes(err: unknown): string[] {
  const codes = new Set<string>();
  const extracted = extractErrorCode(err);
  if (extracted) codes.add(extracted);
  if (err instanceof ApiError && err.code) {
    codes.add(err.code);
  }
  const obj = isPlainObject(err) ? err : undefined;
  if (obj && typeof obj.code === "string" && obj.code) {
    codes.add(obj.code);
  }
  const data = err instanceof ApiError ? err.data : obj?.data;
  if (isPlainObject(data)) {
    if (typeof data.code === "string" && data.code) codes.add(data.code);
    if (typeof data.errorCode === "string" && data.errorCode) codes.add(data.errorCode);
  }
  return Array.from(codes);
}

function extractRetryAfterSeconds(err: unknown): number {
  const obj = isPlainObject(err) ? err : undefined;
  const data = err instanceof ApiError ? err.data : obj?.data;
  if (isPlainObject(data) && typeof data.retryAfterSeconds === "number" && Number.isFinite(data.retryAfterSeconds)) {
    return data.retryAfterSeconds;
  }
  if (obj && typeof obj.retryAfterSeconds === "number" && Number.isFinite(obj.retryAfterSeconds)) {
    return obj.retryAfterSeconds;
  }
  return 0;
}

function extractHttpStatus(err: unknown): number | undefined {
  if (err instanceof ApiError) return err.status;
  if (isPlainObject(err) && typeof err.status === "number" && Number.isFinite(err.status)) {
    return err.status;
  }
  return undefined;
}

/**
 * SPEC v2.1-r3 §2.5 (R2-5):
 * Targeted transient retry policy for read-only startup/core queries.
 * - Max 4 retries (500ms -> 1000ms -> 2000ms -> 2000ms).
 * - Exclusions evaluated FIRST (retryAfterSeconds > 0, action-required/rate-limit codes, 4xx).
 * - Allows real Morning host transient error codes and network errors (no status / status 500 without excluded code).
 */
export function shouldRetryTransientReadError(failureCount: number, err: unknown): boolean {
  if (failureCount >= TRANSIENT_RETRY_MAX_COUNT) return false;

  // Exclude FIRST
  if (extractRetryAfterSeconds(err) > 0) return false;

  const codes = collectCandidateCodes(err);
  if (codes.some((code) => EXCLUDED_RETRY_CODES.has(code))) return false;

  const status = extractHttpStatus(err);
  if (typeof status === "number" && status >= 400 && status < 500) return false;

  // Allow retry on real transient error codes
  if (codes.some((code) => ALLOWED_TRANSIENT_CODES.has(code))) return true;

  // Allow retry on network errors (no HTTP status or normalized 500 with no non-transient code)
  if (status === undefined || status === 0) return true;
  if (status === 500 && codes.length === 0) return true;

  return false;
}

export function transientRetryDelay(attemptIndex: number): number {
  const clamped = Math.max(0, Math.min(attemptIndex, TRANSIENT_RETRY_DELAYS_MS.length - 1));
  return TRANSIENT_RETRY_DELAYS_MS[clamped];
}
