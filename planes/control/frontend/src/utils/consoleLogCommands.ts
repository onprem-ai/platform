/**
 * The only module that knows the console log command URLs: reading and
 * downloading a finished stream's archive, and following an inference service
 * replica's output (docs/proposals/console-log-follow.md).
 *
 * Live chunks never come from here: they arrive on the `console_log_stream`
 * Socket.IO channel. These calls read the durable archive and manage a
 * follow's lease. Errors are rethrown untouched; the control plane's `detail`
 * is a complete operator-facing sentence the caller renders verbatim.
 */
import axios from 'axios'
import { INFERENCE_SERVICES_COMMAND_PATH } from '@/utils/inferenceServiceCommands'

export const LOGS_COMMAND_PATH = '/api/v1/logs'

/** How often an open follow renews its lease. The control plane grants 90 s
 * per renewal, so two renewals can be lost before the node stops the follow. */
export const CONSOLE_LOG_FOLLOW_RENEW_INTERVAL_MILLISECONDS = 30_000

/** Mirrors the control-plane read-archive response field-for-field. */
export interface ConsoleLogArchiveText {
  console_log_stream_id: string
  /** The archive's text: the whole log, or its last part when `truncated`,
   * in which case the first line says how much was left out. */
  text: string
  truncated: boolean
  archive_byte_size: number
}

/** Mirrors the control-plane follow-output response field-for-field. */
export interface ConsoleLogFollow {
  console_log_stream_id: string
  follow_until: string
}

export async function readConsoleLogArchive(consoleLogStreamId: string): Promise<ConsoleLogArchiveText> {
  const response = await axios.post<ConsoleLogArchiveText>(
    `${LOGS_COMMAND_PATH}/read-archive`,
    { console_log_stream_id: consoleLogStreamId },
  )
  return response.data
}

/** A plain navigation target, not an axios call: the whole log streams to
 * disk through the browser's own download, however large it is. */
export function consoleLogArchiveDownloadUrl(consoleLogStreamId: string): string {
  return `${LOGS_COMMAND_PATH}/download-archive?console_log_stream_id=${encodeURIComponent(consoleLogStreamId)}`
}

export async function followInferenceServiceReplicaOutput(
  inferenceServiceReplicaId: string,
): Promise<ConsoleLogFollow> {
  const response = await axios.post<ConsoleLogFollow>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/replicas/follow-output`,
    { inference_service_replica_id: inferenceServiceReplicaId },
  )
  return response.data
}

export async function renewInferenceServiceReplicaOutputFollow(consoleLogStreamId: string): Promise<ConsoleLogFollow> {
  const response = await axios.post<ConsoleLogFollow>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/replicas/renew-output-follow`,
    { console_log_stream_id: consoleLogStreamId },
  )
  return response.data
}

export async function stopInferenceServiceReplicaOutputFollow(consoleLogStreamId: string): Promise<void> {
  await axios.post(
    `${INFERENCE_SERVICES_COMMAND_PATH}/replicas/stop-output-follow`,
    { console_log_stream_id: consoleLogStreamId },
  )
}
