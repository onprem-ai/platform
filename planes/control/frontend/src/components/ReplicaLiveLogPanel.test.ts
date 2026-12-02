import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

// The follow's lease is the whole contract of this component: open on mount,
// renew while mounted, stop on unmount. The commands are mocked, and the
// panel it renders is a stub that shows which stream it was given.
const commands = vi.hoisted(() => ({
  followInferenceServiceReplicaOutput: vi.fn(),
  renewInferenceServiceReplicaOutputFollow: vi.fn(),
  stopInferenceServiceReplicaOutputFollow: vi.fn(),
}))
vi.mock('@/utils/consoleLogCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/consoleLogCommands')>()),
  ...commands,
}))

import ReplicaLiveLogPanel from '@/components/ReplicaLiveLogPanel.vue'
import { CONSOLE_LOG_FOLLOW_RENEW_INTERVAL_MILLISECONDS } from '@/utils/consoleLogCommands'

const STREAM_ID = '5f0c2e8e-7a51-4d0e-9b8a-1f9d3c2b4a60'

function mountPanel() {
  return mount(ReplicaLiveLogPanel, {
    props: { inferenceServiceReplicaId: 'replica-1' },
    global: {
      stubs: {
        ConsoleLogPanel: {
          props: ['consoleLogStreamId', 'archived'],
          template: '<div data-testid="console-log-panel-stub">{{ consoleLogStreamId }} {{ archived }}</div>',
        },
      },
    },
  })
}

beforeEach(() => {
  vi.useFakeTimers()
  commands.followInferenceServiceReplicaOutput.mockReset().mockResolvedValue({
    console_log_stream_id: STREAM_ID, follow_until: '2026-09-27T12:01:30Z',
  })
  commands.renewInferenceServiceReplicaOutputFollow.mockReset().mockResolvedValue({
    console_log_stream_id: STREAM_ID, follow_until: '2026-09-27T12:02:00Z',
  })
  commands.stopInferenceServiceReplicaOutputFollow.mockReset().mockResolvedValue(undefined)
})

afterEach(() => {
  vi.useRealTimers()
})

describe('ReplicaLiveLogPanel', () => {
  it('follows the replica on mount and shows the stream the control plane minted, unarchived', async () => {
    const wrapper = mountPanel()
    await flushPromises()
    expect(commands.followInferenceServiceReplicaOutput).toHaveBeenCalledWith('replica-1')
    expect(wrapper.get('[data-testid="console-log-panel-stub"]').text()).toBe(`${STREAM_ID} false`)
    wrapper.unmount()
  })

  it('renews the lease on its interval while mounted, and stops the follow on unmount', async () => {
    const wrapper = mountPanel()
    await flushPromises()
    expect(commands.renewInferenceServiceReplicaOutputFollow).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(CONSOLE_LOG_FOLLOW_RENEW_INTERVAL_MILLISECONDS)
    expect(commands.renewInferenceServiceReplicaOutputFollow).toHaveBeenCalledTimes(1)
    expect(commands.renewInferenceServiceReplicaOutputFollow).toHaveBeenCalledWith(STREAM_ID)

    wrapper.unmount()
    expect(commands.stopInferenceServiceReplicaOutputFollow).toHaveBeenCalledWith(STREAM_ID)
    // No renewal after the stop.
    await vi.advanceTimersByTimeAsync(CONSOLE_LOG_FOLLOW_RENEW_INTERVAL_MILLISECONDS * 3)
    expect(commands.renewInferenceServiceReplicaOutputFollow).toHaveBeenCalledTimes(1)
  })

  it('shows the control plane\'s refusal whole when the follow cannot be opened', async () => {
    commands.followInferenceServiceReplicaOutput.mockRejectedValue({
      response: {
        status: 409,
        data: { detail: 'The inference node is not connected to the control plane; live logs are available once it reconnects.' },
      },
    })
    const wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.get('[data-testid="replica-live-log-error"]').text()).toBe(
      'The live logs could not be opened: The inference node is not connected to the control plane; live logs are available once it reconnects.',
    )
    expect(wrapper.find('[data-testid="console-log-panel-stub"]').exists()).toBe(false)
    wrapper.unmount()
    expect(commands.stopInferenceServiceReplicaOutputFollow).not.toHaveBeenCalled()
  })

  it('stops a follow whose answer arrives after the dialog closed', async () => {
    let answer: (value: unknown) => void = () => undefined
    commands.followInferenceServiceReplicaOutput.mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mountPanel()
    wrapper.unmount()
    answer({ console_log_stream_id: STREAM_ID, follow_until: '2026-09-27T12:01:30Z' })
    await flushPromises()
    expect(commands.stopInferenceServiceReplicaOutputFollow).toHaveBeenCalledWith(STREAM_ID)
    expect(commands.renewInferenceServiceReplicaOutputFollow).not.toHaveBeenCalled()
  })

  it('says why the follow could not be kept open, and stops renewing', async () => {
    commands.renewInferenceServiceReplicaOutputFollow.mockRejectedValue({
      response: { status: 409, data: { detail: 'These live logs have ended. Open Live logs again to keep following the model.' } },
    })
    const wrapper = mountPanel()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(CONSOLE_LOG_FOLLOW_RENEW_INTERVAL_MILLISECONDS * 3)
    expect(commands.renewInferenceServiceReplicaOutputFollow).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="replica-live-log-error"]').text()).toBe(
      'The live logs could not be kept open: These live logs have ended. Open Live logs again to keep following the model.',
    )
    wrapper.unmount()
  })
})
