/**
 * Typed builders for the `error_report_inventory` payload and its rows.
 *
 * Every field is the wire form the control plane sends (docs/architecture/error-reports.md, "Storage on the control plane"), so a
 * change to the payload that the store's interfaces do not follow fails to compile
 * here before any assertion runs. Overrides are shallow on purpose: a test that
 * cares about one field says so and inherits the rest of a realistic report.
 *
 * The default row is the case the design was written for: an unexpected exception
 * in a control-plane HTTP handler, with a complete package beside it.
 */
import type {
  ErrorReportInventorySnapshot,
  ErrorReportPackageFileView,
  ErrorReportView,
} from '@/stores/liveStats'
import { CONTROL_PLANE_PACKAGE_LOCATION, CONTROL_PLANE_PLANE } from '@/utils/errorReports'

export const ERROR_REPORT_ID = '0199c1a0-8e1f-7c3a-9b21-4d5e6f708190'

export function errorReportPackageFileFixture(
  overrides: Partial<ErrorReportPackageFileView> = {},
): ErrorReportPackageFileView {
  return {
    path: 'stack_trace.txt',
    byte_size: 48_000,
    description: 'Stack trace with the local variables of every frame, redacted',
    ...overrides,
  }
}

export function errorReportViewFixture(
  overrides: Partial<ErrorReportView> = {},
): ErrorReportView {
  return {
    error_report_id: ERROR_REPORT_ID,
    occurred_at: '2026-09-06T09:05:00Z',
    last_occurred_at: '2026-09-06T09:05:00Z',
    occurrence_count: 1,
    plane: CONTROL_PLANE_PLANE,
    inference_node_id: null,
    domain: 'inference-services',
    operation: 'POST /api/v1/inference-services/deploy',
    error: {
      code: 'unexpected-exception',
      message:
        'insert or update on table "inference_service_replicas" violates foreign key '
        + 'constraint "fk_replica_service"\nDETAIL:  Key (inference_service_id)=(service-1) '
        + 'is not present in table "inference_services".',
      retryable: false,
      context: { statement: 'INSERT INTO inference_service_replicas' },
    },
    exception_class_name: 'sqlalchemy.exc.IntegrityError',
    source_file: 'control_plane/inference_services.py',
    source_function: 'deploy_inference_service',
    source_line: 214,
    involved_object_ids: { deploy_profile_path: 'apertus-8b-instruct' },
    correlation_id: null,
    username: 'admin',
    client_ip: '10.0.0.7',
    package_location: CONTROL_PLANE_PACKAGE_LOCATION,
    package_state: 'AVAILABLE',
    package_state_reason: null,
    package_size_bytes: 12_400_000,
    package_files: [
      errorReportPackageFileFixture(),
      errorReportPackageFileFixture({
        path: 'log_tail.txt',
        byte_size: 1_200_000,
        description: 'The last fifteen minutes of the control plane log, redacted',
      }),
    ],
    retrieved_at: null,
    event_sequence: null,
    ...overrides,
  }
}

export function errorReportInventoryFixture(
  errorReports: ErrorReportView[] = [errorReportViewFixture()],
  generatedAt = '2026-09-06T09:05:01Z',
): ErrorReportInventorySnapshot {
  return { generated_at: generatedAt, error_reports: errorReports }
}
