import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import AgentThreadList from '@/components/agent/AgentThreadList.vue'

const threads = vi.hoisted(() => ({
  list: [] as Record<string, unknown>[],
}))

vi.mock('@/composables/useAgentThreads', () => ({
  useAgentThreads: () => ({
    fetchThreads: async () => threads.list,
    deleteThread: async () => [],
  }),
}))

function thread(id: string, running: boolean) {
  return {
    devops_agent_thread_id: id,
    title: `Thread ${id}`,
    created_at: '2026-11-09T13:00:00Z',
    last_activity_at: '2026-11-09T13:30:00Z',
    message_count: 4,
    running,
  }
}

beforeEach(() => {
  threads.list = [thread('aaaaaaaa-1', true), thread('bbbbbbbb-2', false)]
})

describe('the conversation list', () => {
  it('marks a conversation whose run is in progress', async () => {
    const wrapper = mount(AgentThreadList, { props: { activeThreadId: null } })
    await flushPromises()
    const marks = wrapper.findAll('[data-testid="agent-thread-running"]')
    expect(marks).toHaveLength(1)
    expect(wrapper.text()).toContain('running')
  })

  it("follows the shown conversation's run live, without reading the list again", async () => {
    const wrapper = mount(AgentThreadList, {
      props: { activeThreadId: 'bbbbbbbb-2', liveRunState: { threadId: 'bbbbbbbb-2', running: true } },
    })
    await flushPromises()
    expect(wrapper.findAll('[data-testid="agent-thread-running"]')).toHaveLength(2)

    await wrapper.setProps({ liveRunState: { threadId: 'aaaaaaaa-1', running: false } })
    expect(wrapper.findAll('[data-testid="agent-thread-running"]')).toHaveLength(0)
  })
})
