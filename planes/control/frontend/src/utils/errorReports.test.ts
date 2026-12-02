import { describe, expect, it } from 'vitest'
import {
  CONTROL_PLANE_PACKAGE_LOCATION,
  INFERENCE_NODE_PACKAGE_LOCATION,
  INFERENCE_NODE_PLANE,
  canRetrieveFromNode,
  describePackageState,
  errorReportDetailPath,
  errorReportGroupOccurrenceCount,
  firstLine,
  groupConsecutiveErrorReports,
  hasDownloadablePackage,
  isCrash,
  planeLabel,
} from '@/utils/errorReports'
import { PILL_AMBER, PILL_NEUTRAL, PILL_PRIMARY } from '@/utils/statusPill'
import { ERROR_REPORT_ID, errorReportViewFixture } from '@/testing/errorReportFixture'

describe('isCrash', () => {
  it('names an unexpected exception a crash, because that is what "crashes only" filters on', () => {
    expect(isCrash(errorReportViewFixture())).toBe(true)
  })

  it('leaves a failure the platform described with its own code alone', () => {
    expect(isCrash(errorReportViewFixture({
      error: { code: 'container-oom-killed', message: 'Killed', retryable: true, context: {} },
    }))).toBe(false)
  })
})

describe('planeLabel', () => {
  it('says the five planes in the words an operator reads elsewhere', () => {
    expect(planeLabel('ERROR_REPORT_PLANE_CONTROL_PLANE')).toBe('Control plane')
    expect(planeLabel(INFERENCE_NODE_PLANE)).toBe('Inference node')
    expect(planeLabel('ERROR_REPORT_PLANE_API_GATEWAY')).toBe('API gateway')
    expect(planeLabel('ERROR_REPORT_PLANE_FRONTEND')).toBe('Browser')
    expect(planeLabel('ERROR_REPORT_PLANE_CLI_CTL')).toBe('onprem-ai-cli-ctl')
  })

  it('shows a plane from a newer control plane verbatim instead of hiding it', () => {
    expect(planeLabel('ERROR_REPORT_PLANE_LOAD_BALANCER')).toBe('Load balancer')
  })
})

describe('describePackageState', () => {
  it('gives every state the control plane can store an operator label and a pill', () => {
    expect(describePackageState('PENDING')).toEqual({
      label: 'Collecting', pillClass: PILL_NEUTRAL, inProgress: true,
    })
    expect(describePackageState('AVAILABLE')).toEqual({
      label: 'Ready', pillClass: PILL_PRIMARY, inProgress: false,
    })
    expect(describePackageState('PARTIAL')).toEqual({
      label: 'Partial (collection failed)', pillClass: PILL_AMBER, inProgress: false,
    })
    expect(describePackageState('RETRIEVING')).toEqual({
      label: 'Retrieving from node', pillClass: PILL_AMBER, inProgress: true,
    })
    expect(describePackageState('RETRIEVED')).toEqual({
      label: 'Ready (retrieved)', pillClass: PILL_PRIMARY, inProgress: false,
    })
    expect(describePackageState('EVICTED')).toEqual({
      label: 'Removed (storage limit)', pillClass: PILL_NEUTRAL, inProgress: false,
    })
  })

  it('shows a state it does not know verbatim in a neutral pill', () => {
    expect(describePackageState('ARCHIVED')).toEqual({
      label: 'Archived', pillClass: PILL_NEUTRAL, inProgress: false,
    })
  })
})

describe('hasDownloadablePackage', () => {
  it('is true only when bytes sit on the control plane', () => {
    expect(hasDownloadablePackage(errorReportViewFixture())).toBe(true)
    expect(hasDownloadablePackage(errorReportViewFixture({ package_state: 'PARTIAL' }))).toBe(true)
    expect(hasDownloadablePackage(errorReportViewFixture({ package_state: 'RETRIEVED' }))).toBe(true)
    expect(hasDownloadablePackage(errorReportViewFixture({ package_state: 'PENDING' }))).toBe(false)
    expect(hasDownloadablePackage(errorReportViewFixture({ package_state: 'EVICTED' }))).toBe(false)
    expect(hasDownloadablePackage(errorReportViewFixture({
      package_location: INFERENCE_NODE_PACKAGE_LOCATION,
    }))).toBe(false)
  })
})

describe('canRetrieveFromNode', () => {
  it('is true for a package on an inference node that is ready or partial', () => {
    for (const packageState of ['AVAILABLE', 'PARTIAL']) {
      expect(canRetrieveFromNode(errorReportViewFixture({
        package_location: INFERENCE_NODE_PACKAGE_LOCATION,
        package_state: packageState,
      }))).toBe(true)
    }
  })

  it('is false while it is being retrieved, is gone, or is already on the control plane', () => {
    const cases: [string, string][] = [
      [INFERENCE_NODE_PACKAGE_LOCATION, 'RETRIEVING'],
      [INFERENCE_NODE_PACKAGE_LOCATION, 'PENDING'],
      [INFERENCE_NODE_PACKAGE_LOCATION, 'EVICTED'],
      [CONTROL_PLANE_PACKAGE_LOCATION, 'AVAILABLE'],
      [CONTROL_PLANE_PACKAGE_LOCATION, 'RETRIEVED'],
    ]
    for (const [packageLocation, packageState] of cases) {
      expect(canRetrieveFromNode(errorReportViewFixture({
        package_location: packageLocation,
        package_state: packageState,
      }))).toBe(false)
    }
  })
})

describe('errorReportDetailPath', () => {
  it('builds the path the toast links to and the list rows open', () => {
    expect(errorReportDetailPath(ERROR_REPORT_ID)).toBe(`/error-reports/${ERROR_REPORT_ID}`)
  })
})

describe('groupConsecutiveErrorReports', () => {
  it('collapses consecutive rows that differ only in time into one group', () => {
    const groups = groupConsecutiveErrorReports([
      errorReportViewFixture({ error_report_id: 'newest', occurred_at: '2026-09-06T09:00:00Z' }),
      errorReportViewFixture({ error_report_id: 'middle', occurred_at: '2026-09-06T08:00:00Z' }),
      errorReportViewFixture({ error_report_id: 'oldest', occurred_at: '2026-09-06T07:00:00Z' }),
    ])
    expect(groups).toHaveLength(1)
    expect(groups[0].reports.map((report) => report.error_report_id))
      .toEqual(['newest', 'middle', 'oldest'])
  })

  it('splits the run as soon as any of the four columns differs', () => {
    const rows = [
      errorReportViewFixture({ error_report_id: 'control-plane' }),
      // Where: the other plane, and an inference node.
      errorReportViewFixture({
        error_report_id: 'other-node',
        plane: INFERENCE_NODE_PLANE,
        inference_node_id: 'node-1',
      }),
      // Where: the same plane, but a different inference node.
      errorReportViewFixture({
        error_report_id: 'other-inference-node',
        plane: INFERENCE_NODE_PLANE,
        inference_node_id: 'node-2',
      }),
      // Area.
      errorReportViewFixture({ error_report_id: 'other-area', domain: 'model-images' }),
      // Operation.
      errorReportViewFixture({
        error_report_id: 'other-operation',
        operation: 'GET /api/v1/inference-services/list',
      }),
      // Error code.
      errorReportViewFixture({
        error_report_id: 'other-error-code',
        error: { code: 'operator-command-refused', message: 'Setup is complete', retryable: false, context: {} },
      }),
    ]
    const groups = groupConsecutiveErrorReports(rows)
    expect(groups.map((group) => group.reports[0].error_report_id)).toEqual(
      rows.map((row) => row.error_report_id),
    )
  })

  it('leaves rows that are not next to each other in separate groups', () => {
    const groups = groupConsecutiveErrorReports([
      errorReportViewFixture({ error_report_id: 'first-run' }),
      errorReportViewFixture({
        error_report_id: 'between',
        error: { code: 'unclean-shutdown', message: 'Stopped without its shutdown', retryable: false, context: {} },
      }),
      errorReportViewFixture({ error_report_id: 'second-run' }),
    ])
    expect(groups).toHaveLength(3)
    expect(groups.every((group) => group.reports)).toEqual(true)
    expect(groups.every((group) => group.reports.length === 1)).toBe(true)
  })

  it('counts the coalesced repeats of every member, not only the members', () => {
    const group = groupConsecutiveErrorReports([
      errorReportViewFixture({ occurrence_count: 3 }),
      errorReportViewFixture({ error_report_id: 'repeat', occurrence_count: 2 }),
      errorReportViewFixture({ error_report_id: 'single', occurrence_count: 1 }),
    ])[0]
    expect(errorReportGroupOccurrenceCount(group)).toBe(6)
  })
})

describe('firstLine', () => {
  it('takes the first line for a table cell and leaves the text itself untouched', () => {
    expect(firstLine('first\nsecond\nthird')).toBe('first')
    expect(firstLine('only one')).toBe('only one')
    expect(firstLine('')).toBe('')
  })
})

