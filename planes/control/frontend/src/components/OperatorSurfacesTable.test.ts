import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import OperatorSurfacesTable from '@/components/OperatorSurfacesTable.vue'
import { listOperatorSurfaces } from '@/utils/operatorSurfaceCommands'

vi.mock('@/utils/operatorSurfaceCommands', () => ({ listOperatorSurfaces: vi.fn() }))

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountTable() {
  return mount(OperatorSurfacesTable, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
}

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
}

beforeEach(() => {
  vi.mocked(listOperatorSurfaces).mockReset().mockResolvedValue({
    http_api_base_url: 'https://10.0.4.10:3443',
    openapi_document_url: 'https://10.0.4.10:3443/api/v1/openapi.json',
    mcp_endpoint_url: 'https://10.0.4.10:3443/mcp',
    groups: [
    {
      group: 'http',
      title: 'HTTP',
      areas: [
        {
          area: 'inference_services',
          title: 'Inference services',
          operations: [
            {
              group: 'http',
              operation: 'POST /api/v1/inference-services/deploy',
              summary: 'Deploy Inference Service',
              effect: 'changes_state',
              effect_label: 'changes state',
              effect_explanation: 'Changes the state of the platform.',
              admin_ui: true,
              openapi: true,
              mcp: true,
              cli: false,
              mcp_operation: {
                area: 'inference_services',
                area_title: 'Inference services',
                operation: 'deploy',
                tool: 'inference_services_change',
                flat_tool: 'inference_services_deploy',
                only_reads: false,
                destructive: false,
                description: 'Deploy one inference service of one deploy profile.',
                arguments: [
                  {
                    name: 'deploy_profile_path',
                    type: 'string',
                    required: true,
                    description: 'The deploy profile to deploy.',
                  },
                ],
              },
            },
            {
              group: 'http',
              operation: 'POST /api/v1/inference-services/undeploy',
              summary: 'Undeploy Inference Service',
              effect: 'destructive',
              effect_label: 'destructive',
              effect_explanation: 'Takes something away; an agent asks before running it.',
              admin_ui: true,
              openapi: true,
              mcp: true,
              cli: false,
              mcp_operation: {
                area: 'inference_services',
                area_title: 'Inference services',
                operation: 'undeploy',
                tool: 'inference_services_change',
                flat_tool: 'inference_services_undeploy',
                only_reads: false,
                destructive: true,
                description: 'Stop and remove every replica of one inference service.',
                arguments: [],
              },
            },
          ],
        },
        {
          area: null,
          title: 'Not offered over MCP',
          operations: [
            {
              group: 'http',
              operation: 'POST /api/auth/login',
              summary: 'Login',
              effect: 'changes_state',
              effect_label: 'changes state',
              effect_explanation: 'Changes the state of the platform.',
              admin_ui: true,
              openapi: true,
              mcp: false,
              cli: false,
              mcp_operation: null,
            },
          ],
        },
      ],
    },
    {
      group: 'websocket',
      title: 'WebSocket',
      areas: [
        {
          area: null,
          title: null,
          operations: [
            {
              group: 'websocket',
              operation: 'console_log_stream',
              summary: "One replica's console output",
              effect: null,
              effect_label: null,
              effect_explanation: 'A live channel is subscribed to, not run.',
              admin_ui: true,
              openapi: false,
              mcp: false,
              cli: false,
              mcp_operation: null,
            },
          ],
        },
      ],
    },
  ],
  })
})

afterEach(() => {
  document.body.innerHTML = ''
  vi.restoreAllMocks()
})

describe('OperatorSurfacesTable', () => {
  it('shows every operation in its group, with a mark per surface from the control plane', async () => {
    const wrapper = mountTable()
    await settle()
    expect(byTestId('operator-surface-group-http')!.textContent).toBe('HTTP')
    expect(byTestId('operator-surface-group-websocket')!.textContent).toBe('WebSocket')
    const deploy = byTestId('operator-surface-POST /api/v1/inference-services/deploy')!
    const marks = [...deploy.querySelectorAll('td[title]')].map((cell) => cell.getAttribute('title'))
    expect(marks).toEqual(['UI: yes', 'OpenAPI: yes', 'MCP: yes', 'CLI: no'])
    const channel = byTestId('operator-surface-console_log_stream')!
    expect([...channel.querySelectorAll('td[title]')].map((cell) => cell.getAttribute('title'))).toEqual([
      'UI: yes',
      'OpenAPI: no',
      'MCP: no',
      'CLI: no',
    ])
    wrapper.unmount()
  })

  it('shows the control plane reason when the operations cannot be listed', async () => {
    vi.mocked(listOperatorSurfaces).mockRejectedValue(new Error('___probe___ unreachable'))
    const wrapper = mountTable()
    await settle()
    expect(byTestId('operator-surfaces-error')!.textContent).toContain('___probe___ unreachable')
    wrapper.unmount()
  })

  it('groups HTTP operations under their MCP area and names the tool that runs each', async () => {
    const wrapper = mountTable()
    await settle()
    expect(byTestId('operator-surface-area-inference_services')!.textContent).toBe('Inference services')
    expect(byTestId('operator-surface-area-none')!.textContent).toBe('Not offered over MCP')
    const deployTool = byTestId('operator-surface-mcp-tool-POST /api/v1/inference-services/deploy')!
    expect(deployTool.textContent).toContain('inference_services_change')
    expect(deployTool.textContent).toContain('deploy')
    expect(byTestId('operator-surface-mcp-tool-POST /api/auth/login')!.textContent).toContain('N/A')
    wrapper.unmount()
  })

  it('opens an operation to show the description and arguments an agent reads', async () => {
    const wrapper = mountTable()
    await settle()
    expect(byTestId('operator-surface-detail-POST /api/v1/inference-services/deploy')).toBeNull()
    byTestId('operator-surface-toggle-POST /api/v1/inference-services/deploy')!.click()
    await settle()
    const detail = byTestId('operator-surface-detail-POST /api/v1/inference-services/deploy')!
    expect(detail.textContent).toContain('Deploy one inference service of one deploy profile.')
    expect(detail.textContent).toContain('inference_services_deploy')
    expect(detail.textContent).toContain('deploy_profile_path')
    expect(detail.textContent).toContain('The deploy profile to deploy.')
    byTestId('operator-surface-toggle-POST /api/v1/inference-services/deploy')!.click()
    await settle()
    expect(byTestId('operator-surface-detail-POST /api/v1/inference-services/deploy')).toBeNull()
    wrapper.unmount()
  })

  it('keeps the open control of an operation MCP does not offer drawn but disabled', async () => {
    const wrapper = mountTable()
    await settle()
    const toggle = byTestId('operator-surface-toggle-POST /api/auth/login')!
    expect(toggle.hasAttribute('disabled')).toBe(true)
    expect(toggle.getAttribute('title')).toContain('not offered over MCP')
    wrapper.unmount()
  })

  it('says in its own column what running each operation does', async () => {
    const wrapper = mountTable()
    await settle()
    expect(byTestId('operator-surface-effect-POST /api/v1/inference-services/deploy')!.textContent).toContain(
      'changes state',
    )
    expect(
      byTestId('operator-surface-effect-POST /api/v1/inference-services/undeploy')!.textContent,
    ).toContain('destructive')
    // An operation MCP does not offer still says it.
    expect(byTestId('operator-surface-effect-POST /api/auth/login')!.textContent).toContain('changes state')
    expect(byTestId('operator-surface-effect-console_log_stream')!.textContent).toContain('N/A')
    wrapper.unmount()
  })

  it('shows the addresses to copy and where a key is created', async () => {
    const wrapper = mountTable()
    await settle()
    expect(byTestId('operator-surface-endpoint-http_api_base_url')!.textContent).toBe('https://10.0.4.10:3443')
    expect(byTestId('operator-surface-endpoint-openapi_document_url')!.textContent).toBe(
      'https://10.0.4.10:3443/api/v1/openapi.json',
    )
    expect(byTestId('operator-surface-endpoint-mcp_endpoint_url')!.textContent).toBe('https://10.0.4.10:3443/mcp')
    expect(byTestId('operator-surface-authentication')!.textContent).toContain('Authorization: Bearer <key>')
    expect(wrapper.findComponent(RouterLinkStub).props('to')).toEqual({ name: 'mcp-access' })
    wrapper.unmount()
  })

  it('shows a spinner, not an address, until the control plane answers', async () => {
    vi.mocked(listOperatorSurfaces).mockReturnValue(new Promise(() => {}))
    const wrapper = mountTable()
    await settle()
    expect(byTestId('operator-surface-endpoint-loading-mcp_endpoint_url')).not.toBeNull()
    expect(byTestId('operator-surface-endpoint-mcp_endpoint_url')).toBeNull()
    expect(byTestId('operator-surfaces-loading')).not.toBeNull()
    wrapper.unmount()
  })

  it('draws an operation with its summary on a line of its own', async () => {
    const wrapper = mountTable()
    await settle()
    const summary = byTestId('operator-surface-summary-POST /api/v1/inference-services/deploy')!
    expect(summary.textContent).toBe('Deploy Inference Service')
    expect(summary.classList).toContain('block')
    wrapper.unmount()
  })
})
