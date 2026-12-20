import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'
import AgentChat from '@/components/agent/AgentChat.vue'

type Listener = (payload: { event: string; data: Record<string, unknown> }) => void

const socket = vi.hoisted(() => ({
  listeners: new Map<string, (payload: unknown) => void>(),
  emitted: [] as [string, unknown][],
  followed: [] as (string | null)[],
  connected: true,
}))

vi.mock('@/stores/liveStats', () => ({
  useLiveStatsStore: () => ({
    emitDevopsAgentCommand: (command: string, payload: unknown) => {
      if (!socket.connected) return false
      socket.emitted.push([command, payload])
      return true
    },
    onDevopsAgentEvent: (listener: (payload: unknown) => void) => {
      socket.listeners.set('devops_agent_event', listener)
      return () => socket.listeners.delete('devops_agent_event')
    },
    followDevopsAgentThread: (threadId: string | null) => {
      socket.followed.push(threadId)
    },
  }),
}))
vi.mock('axios', () => ({ default: { post: vi.fn(), get: vi.fn() } }))
vi.mock('@/composables/useMarkdown', () => ({ renderMarkdown: async (text: string) => `<p>${text}</p>` }))
vi.mock('vue-router', () => ({ RouterLink: { template: '<a><slot /></a>' } }))

function agentEvent(event: string, data: Record<string, unknown> = {}) {
  ;(socket.listeners.get('devops_agent_event') as Listener)({ event, data })
}

function mountChat(props: Record<string, unknown> = {}) {
  return mount(AgentChat, {
    props: { routingModelId: 'qwen3-32b', threadId: null, ...props },
    global: { stubs: { AgentChartCard: true } },
  })
}

beforeEach(() => {
  socket.listeners.clear()
  socket.emitted.length = 0
  socket.followed.length = 0
  socket.connected = true
  vi.mocked(axios.post).mockReset()
})

describe('the DevOps agent chat', () => {
  it('sends the message with the chosen model and starts a new thread', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Why is node 3 slow?')
    await wrapper.find('form').trigger('submit')

    expect(socket.emitted).toEqual([
      [
        'devops_agent_chat',
        {
          message: 'Why is node 3 slow?',
          routing_model_id: 'qwen3-32b',
          devops_agent_thread_id: undefined,
          control_plane_api_key_id: undefined,
        },
      ],
    ])
    agentEvent('thread_id', { devops_agent_thread_id: 'thread-1' })
    expect(wrapper.emitted('thread-created')).toEqual([['thread-1']])
  })

  it('sends the chosen control plane API key, so the agent acts with its scopes', async () => {
    const wrapper = mountChat({ controlPlaneApiKeyId: 'key-1' })
    await wrapper.find('textarea').setValue('List the models')
    await wrapper.find('form').trigger('submit')

    expect(socket.emitted[0][1]).toMatchObject({ control_plane_api_key_id: 'key-1' })
  })

  it('closes each tool card by its call id, also when two calls share a tool', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Check both')
    await wrapper.find('form').trigger('submit')
    agentEvent('tool_start', { tool: 'users_read', tool_call_id: 'a', input: {} })
    agentEvent('tool_start', { tool: 'users_read', tool_call_id: 'b', input: {} })
    agentEvent('tool_end', { tool: 'users_read', tool_call_id: 'b', output: 'Error: refused', success: false })
    agentEvent('tool_end', { tool: 'users_read', tool_call_id: 'a', output: '[]', success: true })
    agentEvent('done')
    await flushPromises()

    const cards = wrapper.findAllComponents({ name: 'AgentToolCard' })
    expect(cards.map((card) => [card.props('output'), card.props('success')])).toEqual([
      ['[]', true],
      ['Error: refused', false],
    ])
  })

  it('says in one line that a model call was tried again, and goes on', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Hi')
    await wrapper.find('form').trigger('submit')
    agentEvent('model_call_retried', { attempt: 2, maximum_attempts: 3, reason: 'InternalServerError: HTTP 502' })
    agentEvent('message_chunk', { content: 'Hello' })
    agentEvent('done')
    await flushPromises()

    const line = wrapper.find('[data-testid="agent-model-call-retried"]')
    expect(line.text()).toContain('attempt 2 of 3')
    expect(line.text()).toContain('HTTP 502')
    expect(wrapper.text()).toContain('Hello')
  })

  it('shows a compaction while it runs, then its summary, and goes on', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Go on')
    await wrapper.find('form').trigger('submit')
    agentEvent('compaction_started', { trigger: 'automatic' })
    await flushPromises()

    expect(wrapper.find('[data-testid="agent-compaction"]').text()).toContain('Summarizing the earlier messages')
    expect(wrapper.find('[data-testid="agent-run-status"]').text()).toBe('Summarizing the earlier messages')

    agentEvent('compaction_finished', {
      trigger: 'automatic', outcome: 'compacted', summary: '## Goal\nCheck the accounts.',
      summary_position: 3, first_kept_position: 2, summarized_message_count: 2,
    })
    agentEvent('message_chunk', { content: 'Done.' })
    agentEvent('done')
    await flushPromises()

    expect(wrapper.findAll('[data-testid="agent-compaction"]')).toHaveLength(1)
    expect(wrapper.find('[data-testid="agent-compaction"]').text()).toContain('this page keeps every message')
    expect(wrapper.find('[data-testid="agent-compaction-summary"]').text()).toContain('Check the accounts.')
    expect(wrapper.text()).toContain('Done.')
  })

  it('says that a compaction found nothing to summarize', async () => {
    const wrapper = mountChat({ threadId: null })
    await wrapper.find('textarea').setValue('/compact')
    await wrapper.find('form').trigger('submit')
    agentEvent('compaction_started', { trigger: 'operator' })
    agentEvent('compaction_finished', {
      trigger: 'operator', outcome: 'nothing-to-compact', summary: null,
      summary_position: null, first_kept_position: null, summarized_message_count: 0,
    })
    agentEvent('done')
    await flushPromises()

    expect(wrapper.find('[data-testid="agent-compaction"]').text()).toContain('Nothing to summarize')
    expect(wrapper.find('[data-testid="agent-run-status"]').text()).toBe('Idle')
  })

  it('shows a failed compaction with its error report, and the run goes on', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Go on')
    await wrapper.find('form').trigger('submit')
    agentEvent('compaction_started', { trigger: 'automatic' })
    agentEvent('compaction_failed', {
      trigger: 'automatic', message: 'The conversation was not compacted.', error_report_id: 'er-77',
    })
    agentEvent('message_chunk', { content: 'Still here.' })
    await flushPromises()

    const failed = wrapper.find('[data-testid="agent-compaction-failed"]')
    expect(failed.text()).toContain('The conversation was not compacted.')
    expect(failed.find('[data-testid="api-failure-error-report"]').text()).toContain('er-77')
    expect(wrapper.text()).toContain('Still here.')
  })

  it('removes the running line of a compaction that the operator stopped', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('/compact')
    await wrapper.find('form').trigger('submit')
    agentEvent('compaction_started', { trigger: 'operator' })
    agentEvent('cancelled')
    await flushPromises()

    expect(wrapper.findAll('[data-testid="agent-compaction"]')).toHaveLength(0)
  })

  it('draws a stored summary where the conversation was compacted, and reads the thread again when it is compacted from another place', async () => {
    const stored = (role: string, position: number, content: string, first_kept_position: number | null = null) => ({
      position, role, content, created_at: '2026-10-30T10:00:00Z', stopped_by_operator: false,
      tool_calls: [], tool_call_id: null, tool_name: null, first_kept_position,
    })
    const before = [stored('user', 0, 'Who?'), stored('assistant', 1, 'One account.')]
    vi.mocked(axios.post).mockResolvedValueOnce({ data: { thread: {}, messages: before } })
    const wrapper = mountChat({ threadId: 'thread-1' })
    await flushPromises()
    expect(wrapper.findAll('[data-testid="agent-compaction"]')).toHaveLength(0)

    vi.mocked(axios.post).mockResolvedValueOnce({
      data: { thread: {}, messages: [...before, stored('compaction_summary', 2, 'The summary.', 2)] },
    })
    agentEvent('compaction_finished', { devops_agent_thread_id: 'thread-1', trigger: 'operator', outcome: 'compacted', summary: 'The summary.' })
    await flushPromises()

    expect(axios.post).toHaveBeenCalledTimes(2)
    expect(wrapper.find('[data-testid="agent-compaction-summary"]').text()).toBe('The summary.')
    // Every message is still on the page.
    expect(wrapper.text()).toContain('Who?')
    expect(wrapper.text()).toContain('One account.')
  })

  it('shows a failure with its error report', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Hi')
    await wrapper.find('form').trigger('submit')
    agentEvent('error', { message: 'The model could not answer.', error_report_id: 'er-123' })
    await flushPromises()

    expect(wrapper.find('[data-testid="agent-error"]').text()).toContain('The model could not answer.')
    expect(wrapper.find('[data-testid="api-failure-error-report"]').text()).toContain('er-123')
  })

  it('says so when the page is not connected, instead of a bubble that never answers', async () => {
    socket.connected = false
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Hi')
    await wrapper.find('form').trigger('submit')

    expect(wrapper.find('[data-testid="agent-error"]').text()).toContain('not connected')
    expect(wrapper.findAll('.justify-end')).toHaveLength(0)
  })

  it('draws a stored thread with each tool result joined to its call', async () => {
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        thread: {},
        messages: [
          { position: 0, role: 'user', content: 'Who?', created_at: '2026-10-30T10:00:00Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
          {
            position: 1, role: 'assistant', content: '', created_at: '2026-10-30T10:00:01Z', stopped_by_operator: false,
            tool_calls: [{ tool_call_id: 'c1', tool_name: 'users_read', arguments: { operation: 'list' } }],
            tool_call_id: null, tool_name: null,
          },
          { position: 2, role: 'tool', content: '["admin"]', created_at: '2026-10-30T10:00:02Z', stopped_by_operator: false, tool_calls: [], tool_call_id: 'c1', tool_name: 'users_read' },
          { position: 3, role: 'assistant', content: 'One account.', created_at: '2026-10-30T10:00:03Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
        ],
      },
    })
    const wrapper = mountChat({ threadId: 'thread-1' })
    await flushPromises()

    expect(axios.post).toHaveBeenCalledWith('/api/v1/devops-agent/threads/get', { devops_agent_thread_id: 'thread-1' })
    const card = wrapper.findComponent({ name: 'AgentToolCard' })
    expect(card.props('output')).toBe('["admin"]')
    expect(card.props('success')).toBe(true)
    expect(card.props('loading')).toBe(false)
    expect(wrapper.text()).toContain('One account.')
  })

  it('draws a stored call without a result as still running, not finished', async () => {
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        thread: {},
        messages: [
          { position: 0, role: 'user', content: 'Benchmark it', created_at: '2026-11-09T13:20:00Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
          {
            position: 1, role: 'assistant', content: 'Waiting.', created_at: '2026-11-09T13:25:54Z', stopped_by_operator: false,
            tool_calls: [{ tool_call_id: 'w1', tool_name: 'wait_seconds', arguments: { seconds: 300, reason: 'benchmark' } }],
            tool_call_id: null, tool_name: null,
          },
        ],
      },
    })
    const wrapper = mountChat({ threadId: 'thread-1' })
    await flushPromises()

    const card = wrapper.findComponent({ name: 'AgentToolCard' })
    expect(card.props('loading')).toBe(true)
    expect(card.props('startedAt')).toBe('2026-11-09T13:25:54Z')
  })

  it('follows the thread it shows, and picks up a run already in progress', async () => {
    const stored = {
      data: {
        thread: {},
        messages: [
          { position: 0, role: 'user', content: 'Benchmark it', created_at: '2026-11-09T13:20:00Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
          { position: 1, role: 'assistant', content: 'Starting.', created_at: '2026-11-09T13:20:04Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
        ],
      },
    }
    vi.mocked(axios.post).mockResolvedValue(stored)
    const wrapper = mountChat({ threadId: 'thread-1' })
    await flushPromises()
    expect(socket.followed).toEqual(['thread-1'])

    agentEvent('following', { devops_agent_thread_id: 'thread-1', running: true })
    await flushPromises()
    // The last answer goes on live: its next events land in it, and Stop names the thread.
    agentEvent('message_chunk', { devops_agent_thread_id: 'thread-1', content: ' Done.' })
    await flushPromises()
    expect(wrapper.text()).toContain('Starting. Done.')
    await wrapper.find('button[title="Stop the running response"]').trigger('click')
    expect(socket.emitted).toContainEqual(['devops_agent_stop', { devops_agent_thread_id: 'thread-1' }])

    // An event of another thread is not this page's.
    agentEvent('message_chunk', { devops_agent_thread_id: 'thread-2', content: 'elsewhere' })
    await flushPromises()
    expect(wrapper.text()).not.toContain('elsewhere')
  })

  it('reads the steps it missed when its connection comes back during a run', async () => {
    const first = {
      data: {
        thread: {},
        messages: [
          { position: 0, role: 'user', content: 'Benchmark it', created_at: '2026-11-09T13:20:00Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
          { position: 1, role: 'assistant', content: 'Starting.', created_at: '2026-11-09T13:20:04Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
        ],
      },
    }
    const later = {
      data: {
        thread: {},
        messages: [
          ...first.data.messages,
          { position: 2, role: 'assistant', content: ' Halfway.', created_at: '2026-11-09T13:40:00Z', stopped_by_operator: false, tool_calls: [], tool_call_id: null, tool_name: null },
        ],
      },
    }
    vi.mocked(axios.post).mockResolvedValueOnce(first).mockResolvedValueOnce(later)
    const wrapper = mountChat({ threadId: 'thread-1' })
    await flushPromises()
    agentEvent('following', { devops_agent_thread_id: 'thread-1', running: true })
    await flushPromises()

    // The connection came back: the store follows again and the control plane answers.
    agentEvent('following', { devops_agent_thread_id: 'thread-1', running: true })
    await flushPromises()

    expect(wrapper.text()).toContain('Halfway.')
    expect(wrapper.text().match(/Starting\./g)).toHaveLength(1)
    // The reload made to catch up does not follow a second time.
    expect(socket.followed).toEqual(['thread-1'])
  })

  it('always shows the run state: idle, or what the agent does now', async () => {
    const wrapper = mountChat()
    const status = () => wrapper.find('[data-testid="agent-run-status"]').text()
    expect(status()).toBe('Idle')

    await wrapper.find('textarea').setValue('Benchmark it')
    await wrapper.find('form').trigger('submit')
    expect(status()).toBe('The agent is working')

    agentEvent('tool_start', { tool: 'wait_seconds', tool_call_id: 'w1', input: { seconds: 300, reason: 'benchmark run in progress' } })
    await flushPromises()
    expect(status()).toBe('Waiting: benchmark run in progress')

    agentEvent('tool_end', { tool: 'wait_seconds', tool_call_id: 'w1', output: 'Waited', success: true })
    agentEvent('tool_start', { tool: 'inference_services_read', tool_call_id: 'r1', input: { operation: 'replicas_benchmark_get' } })
    await flushPromises()
    expect(status()).toBe('Running inference_services_read: replicas_benchmark_get')

    agentEvent('done')
    await flushPromises()
    expect(status()).toBe('Idle')
  })

  it('streams the thinking into its box, and closes the box when the answer starts', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Check the replicas')
    await wrapper.find('form').trigger('submit')

    agentEvent('thinking_chunk', { content: 'The replica' })
    agentEvent('thinking_chunk', { content: ' is starting.' })
    await flushPromises()
    const box = wrapper.findComponent({ name: 'AgentThinkingBox' })
    expect(box.props('content')).toBe('The replica is starting.')
    expect(box.props('active')).toBe(true)
    expect(wrapper.find('[data-testid="agent-run-status"]').text()).toBe('Thinking')

    agentEvent('message_chunk', { content: 'Both are ready.' })
    await flushPromises()
    expect(box.props('active')).toBe(false)
    expect(wrapper.find('[data-testid="agent-run-status"]').text()).toBe('The agent is working')
  })

  it('stops following at the smallest scroll up, and follows again at the end', async () => {
    const wrapper = mountChat()
    await wrapper.find('textarea').setValue('Benchmark it')
    await wrapper.find('form').trigger('submit')
    const scrollerWrapper = wrapper.find('.agent-messages-scroll')
    const scroller = scrollerWrapper.element as HTMLElement
    let height = 2000
    Object.defineProperty(scroller, 'scrollHeight', { configurable: true, get: () => height })
    Object.defineProperty(scroller, 'clientHeight', { configurable: true, value: 500 })
    agentEvent('message_chunk', { content: 'Output.' })
    await flushPromises()
    expect(scroller.scrollTop).toBe(2000)

    // One small wheel step up, still near the end: the output no longer pulls the view.
    await scrollerWrapper.trigger('wheel', { deltaY: -10 })
    scroller.scrollTop = 1490
    await scrollerWrapper.trigger('scroll')
    height = 2400
    agentEvent('message_chunk', { content: ' More.' })
    await flushPromises()
    expect(scroller.scrollTop).toBe(1490)

    // Back down to the end: it follows again.
    scroller.scrollTop = 1900
    await scrollerWrapper.trigger('scroll')
    height = 2800
    agentEvent('message_chunk', { content: ' And more.' })
    await flushPromises()
    expect(scroller.scrollTop).toBe(2800)
  })

  it('puts the cursor in the message field for a new conversation', async () => {
    vi.mocked(axios.post).mockResolvedValue({ data: { thread: {}, messages: [] } })
    const wrapper = mount(AgentChat, {
      props: { routingModelId: 'qwen3-32b', threadId: 'thread-1' },
      global: { stubs: { AgentChartCard: true } },
      attachTo: document.body,
    })
    await flushPromises()
    ;(document.activeElement as HTMLElement | null)?.blur()

    await wrapper.setProps({ threadId: null })
    await flushPromises()
    expect(document.activeElement).toBe(wrapper.find('textarea').element)
    wrapper.unmount()
  })
})
