import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import {
  errorReportPackageDownloadFilename,
  errorReportPackageDownloadUrl,
  getErrorReport,
  listErrorReports,
  retrieveErrorReportPackage,
} from '@/utils/errorReportCommands'
import { ERROR_REPORT_ID, errorReportViewFixture } from '@/testing/errorReportFixture'
import { INFERENCE_NODE_PLANE } from '@/utils/errorReports'

vi.mock('axios', () => ({ default: { post: vi.fn() } }))

beforeEach(() => {
  vi.mocked(axios.post).mockReset()
})

describe('listErrorReports', () => {
  it('sends only the filters it was given', async () => {
    vi.mocked(axios.post).mockResolvedValue({
      data: { generated_at: '2026-09-06T09:05:01Z', error_reports: [] },
    })
    await listErrorReports({
      plane: INFERENCE_NODE_PLANE,
      inference_node_id: 'node-1',
      crashes_only: true,
      occurred_before: '2026-09-06T09:00:00Z',
      page_size: 200,
    })
    expect(axios.post).toHaveBeenCalledWith('/api/v1/error-reports/list', {
      plane: INFERENCE_NODE_PLANE,
      inference_node_id: 'node-1',
      crashes_only: true,
      occurred_before: '2026-09-06T09:00:00Z',
      page_size: 200,
    })
  })

  it('returns the rows the control plane sent, in the order it sent them', async () => {
    const rows = [errorReportViewFixture(), errorReportViewFixture({ error_report_id: 'second' })]
    vi.mocked(axios.post).mockResolvedValue({
      data: { generated_at: '2026-09-06T09:05:01Z', error_reports: rows },
    })
    await expect(listErrorReports()).resolves.toEqual(rows)
    expect(axios.post).toHaveBeenCalledWith('/api/v1/error-reports/list', {})
  })
})

describe('getErrorReport', () => {
  it('asks for one report and returns the row with its frames', async () => {
    const error_report = errorReportViewFixture()
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        error_report,
        stack_trace: 'File "control_plane/inference_services.py", line 214',
        stack_trace_absent_reason: null,
      },
    })
    const result = await getErrorReport(ERROR_REPORT_ID)
    expect(axios.post).toHaveBeenCalledWith('/api/v1/error-reports/get', {
      error_report_id: ERROR_REPORT_ID,
    })
    expect(result.error_report).toEqual(error_report)
    expect(result.stack_trace).toContain('line 214')
    expect(result.stack_trace_absent_reason).toBeNull()
  })

  it('keeps the reason there are no frames, whole', async () => {
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        error_report: errorReportViewFixture(),
        stack_trace: null,
        stack_trace_absent_reason:
          'The error report package was removed to stay under the storage limit.',
      },
    })
    const result = await getErrorReport(ERROR_REPORT_ID)
    expect(result.stack_trace).toBeNull()
    expect(result.stack_trace_absent_reason).toBe(
      'The error report package was removed to stay under the storage limit.',
    )
  })

  it('lets the control plane refusal through untouched, sentence and all', async () => {
    const refusal = {
      response: { status: 409, data: { detail: 'gpu-host-01 is not connected to the control plane' } },
    }
    vi.mocked(axios.post).mockRejectedValue(refusal)
    await expect(getErrorReport(ERROR_REPORT_ID)).rejects.toBe(refusal)
  })
})

describe('retrieveErrorReportPackage', () => {
  it('posts the report id and returns the transfer the control plane started', async () => {
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        error_report_id: ERROR_REPORT_ID,
        file_transfer_id: '0199c1a0-8e1f-7c3a-9b21-4d5e6f708191',
        resource_name: `inference-nodes/node-1/error-reports/${ERROR_REPORT_ID}/package.zip`,
        deadline: '2026-09-07T10:10:00Z',
      },
    })

    const result = await retrieveErrorReportPackage(ERROR_REPORT_ID)

    expect(axios.post).toHaveBeenCalledWith('/api/v1/error-reports/retrieve-package', {
      error_report_id: ERROR_REPORT_ID,
    })
    expect(result.file_transfer_id).toBe('0199c1a0-8e1f-7c3a-9b21-4d5e6f708191')
    expect(result.deadline).toBe('2026-09-07T10:10:00Z')
  })
})

describe('errorReportPackageDownloadUrl', () => {
  it('carries the id as a query parameter, and names the file after the report', () => {
    expect(errorReportPackageDownloadUrl(ERROR_REPORT_ID)).toBe(
      `/api/v1/error-reports/download-package?error_report_id=${ERROR_REPORT_ID}`,
    )
    expect(errorReportPackageDownloadFilename(ERROR_REPORT_ID)).toBe(
      `error-report-${ERROR_REPORT_ID}.zip`,
    )
  })
})
