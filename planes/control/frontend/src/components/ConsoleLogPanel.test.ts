import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'

// The terminal's write surface, spied: the panel's rendering brain (progress
// lines, banners, the terminal marker) is driven through writeLine and
// writeNotice, and jsdom cannot host xterm's canvas measurements anyway.
const { writeLine, writeNotice, clear } = vi.hoisted(() => ({
  writeLine: vi.fn(),
  writeNotice: vi.fn(),
  clear: vi.fn(),
}))

vi.mock('@/components/XTerminal.vue', () => ({
  default: {
    name: 'XTerminal',
    template: '<div data-testid="xterm-stub"></div>',
    setup(_props: unknown, { expose }: { expose: (exposed: unknown) => void }) {
      expose({ writeLine, writeNotice, clear })
      return {}
    },
  },
}))

// One fake socket shared by the mocked module factory, the same harness the
// store's own tests use: the store's refcount and the panel's incremental
// writer are real, only the transport is faked.
const socketHandlers = new Map<string, (payload: unknown) => void>()
const emitted: { event: string; channel: unknown; parameters?: unknown }[] = []
const fakeSocket = {
  active: false,
  id: 'sid-1',
  on(event: string, handler: (payload: unknown) => void): void {
    socketHandlers.set(event, handler)
  },
  emit(event: string, channel: unknown, parameters?: unknown): void {
    emitted.push({ event, channel, parameters })
  },
  connect(): void {
    this.active = true
  },
  disconnect(): void {
    this.active = false
  },
}

vi.mock('socket.io-client', () => ({
  io: () => fakeSocket,
  Socket: class {},
}))

// The store reads the control plane's version again after a reconnect.
vi.mock('@/composables/useControlPlaneFacts', () => ({
  useControlPlaneFacts: () => ({ readAgain: () => Promise.resolve() }),
}))

// The archive read is the one HTTP call the panel makes; the command module is
// mocked so a test decides what the control plane answers.
const { readConsoleLogArchive } = vi.hoisted(() => ({ readConsoleLogArchive: vi.fn() }))
vi.mock('@/utils/consoleLogCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/consoleLogCommands')>()),
  readConsoleLogArchive,
}))

import ConsoleLogPanel from '@/components/ConsoleLogPanel.vue'
import { flushPromises } from '@vue/test-utils'

const STREAM_ID = '0b6f60d1-93b1-4e8f-8b0e-30cb2f38d0a3'

function chunkPayload(sequence: number, lines: string[], extra: Record<string, unknown> = {}) {
  return {
    console_log_stream_id: STREAM_ID,
    inference_node_id: '487be2ba-ef1e-453b-9d6b-9f6b75732ff5',
    console_log_source: 'CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE',
    operation_reference: 'update-operation-1',
    sequence,
    lines,
    stream_started: sequence === 1,
    stream_finished: null,
    omitted_line_count: 0,
    output_source: '',
    occurred_at: '2026-09-15T12:00:00Z',
    cp_backend_instance_id: '11111111-1111-1111-1111-111111111111',
    ...extra,
  }
}

function statePayload(exists: boolean, extra: Record<string, unknown> = {}) {
  return {
    console_log_stream_id: STREAM_ID,
    exists,
    inference_node_id: exists ? '487be2ba-ef1e-453b-9d6b-9f6b75732ff5' : null,
    console_log_source: exists ? 'CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE' : null,
    operation_reference: exists ? 'update-operation-1' : null,
    started_at: exists ? '2026-09-15T12:00:00Z' : null,
    finished_at: null,
    outcome: null,
    final_sequence: null,
    archive_object_key: null,
    archive_byte_size: null,
    archive_sha256: null,
    archive_unavailable_reason: null,
    ...extra,
  }
}

async function mountedPanel(props: Record<string, unknown> = {}) {
  const wrapper = mount(ConsoleLogPanel, {
    props: { consoleLogStreamId: STREAM_ID, ...props },
  })
  return wrapper
}

function deliverConsoleLog(payload: unknown): void {
  socketHandlers.get('console_log_stream')?.(payload)
}

describe('ConsoleLogPanel', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    socketHandlers.clear()
    emitted.length = 0
    fakeSocket.active = false
    writeLine.mockClear()
    writeNotice.mockClear()
    clear.mockClear()
    readConsoleLogArchive.mockReset()
  })

  it('subscribes to the stream room with the id as parameters on mount', async () => {
    await mountedPanel()
    expect(emitted).toEqual([
      {
        event: 'subscribe',
        channel: 'console_log_stream',
        parameters: { console_log_stream_id: STREAM_ID },
      },
    ])
  })

  it('shows its waiting state before the operation prints anything', async () => {
    const wrapper = await mountedPanel()
    deliverConsoleLog(statePayload(false))
    await nextTick()
    expect(wrapper.find('[data-testid="console-log-waiting"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="console-log-status-waiting"]').exists()).toBe(true)
  })

  it('subscribes to nothing and waits when the stream id is null', async () => {
    const wrapper = await mountedPanel({ consoleLogStreamId: null })
    expect(emitted).toEqual([])
    expect(wrapper.find('[data-testid="console-log-waiting"]').exists()).toBe(true)
  })

  it('writes the chunks in order and turns running', async () => {
    const wrapper = await mountedPanel()
    deliverConsoleLog(statePayload(true))
    deliverConsoleLog(chunkPayload(1, ['Starting the update']))
    deliverConsoleLog(chunkPayload(2, ['47% |███ | 32 MiB/s']))
    await nextTick()
    expect(writeLine).toHaveBeenCalledWith('Starting the update')
    expect(writeLine).toHaveBeenCalledWith('47% |███ | 32 MiB/s')
    expect(wrapper.find('[data-testid="console-log-status-running"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="console-log-waiting"]').exists()).toBe(false)
  })

  it('reads only the new tail of a full window and updates the outcome after rollover', async () => {
    const wrapper = await mountedPanel()
    const oldSequence = vi.fn(() => 1000)
    for (let sequence = 1; sequence <= 2000; sequence++) {
      const chunk = chunkPayload(sequence, [String(sequence)])
      if (sequence === 1000) Object.defineProperty(chunk, 'sequence', { get: oldSequence })
      deliverConsoleLog(chunk)
    }
    await nextTick()
    expect(writeLine).toHaveBeenCalledTimes(2000)
    expect(wrapper.find('[data-testid="console-log-status-running"]').exists()).toBe(true)
    writeLine.mockClear()
    oldSequence.mockClear()

    deliverConsoleLog(chunkPayload(2001, ['almost done']))
    deliverConsoleLog(chunkPayload(2002, ['done'], { stream_finished: 'CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED' }))
    await nextTick()
    expect(writeLine.mock.calls).toEqual([['almost done'], ['done']])
    expect(oldSequence).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="console-log-status-succeeded"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('renders the terminal marker from the structured outcome, not log text', async () => {
    const wrapper = await mountedPanel()
    deliverConsoleLog(chunkPayload(1, ['Starting the update']))
    deliverConsoleLog(
      chunkPayload(2, [], {
        stream_finished: 'CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED',
      }),
    )
    await nextTick()
    expect(writeNotice).toHaveBeenCalledWith('--- finished: succeeded ---', 'green')
    expect(wrapper.find('[data-testid="console-log-status-succeeded"]').exists()).toBe(true)
    // The terminal stays readable after the end: no auto-clear.
    expect(clear).not.toHaveBeenCalled()
  })

  it('marks a gap visibly, never silently', async () => {
    await mountedPanel()
    deliverConsoleLog(chunkPayload(1, ['Starting the update']))
    // The buffer dropped chunk 2's window: a jump the panel must name.
    deliverConsoleLog(
      chunkPayload(3, ['Pulling 5 of 12 files'], { omitted_line_count: 4 }),
    )
    await nextTick()
    expect(writeNotice).toHaveBeenCalledWith(
      'some lines were not shown live; the archived console log has the complete output',
      'yellow',
    )
    expect(writeNotice).toHaveBeenCalledWith(
      '4 lines were not shown live; the archived console log has the complete output',
      'yellow',
    )
    expect(writeLine).toHaveBeenCalledWith('Pulling 5 of 12 files')
  })

  it('skips replayed duplicates after a reconnect, so the terminal keeps its place', async () => {
    await mountedPanel()
    deliverConsoleLog(chunkPayload(1, ['Starting the update']))
    deliverConsoleLog(chunkPayload(2, ['second line']))
    await nextTick()
    writeLine.mockClear()
    // The reconnect replays the window from the top.
    deliverConsoleLog(statePayload(true))
    deliverConsoleLog(chunkPayload(1, ['Starting the update']))
    deliverConsoleLog(chunkPayload(2, ['second line']))
    await nextTick()
    expect(writeLine).not.toHaveBeenCalled()
  })

  it('prints banners when the connection drops and returns, only once something is written', async () => {
    await mountedPanel()
    // Nothing written yet: a drop now is silent -- a frozen empty pane and a
    // working empty pane look alike by design.
    socketHandlers.get('disconnect')?.('transport close')
    await nextTick()
    socketHandlers.get('connect')?.(undefined)
    await nextTick()
    expect(writeNotice).not.toHaveBeenCalled()
    deliverConsoleLog(chunkPayload(1, ['Starting the update']))
    await nextTick()
    socketHandlers.get('disconnect')?.('transport close')
    // Vue's watchers are pre-flush: the drop must land before the return for
    // the transition to be seen at all.
    await nextTick()
    socketHandlers.get('connect')?.(undefined)
    await nextTick()
    expect(writeNotice).toHaveBeenCalledWith(
      'the connection to the control plane was lost; reconnecting…',
      'yellow',
    )
    expect(writeNotice).toHaveBeenCalledWith(
      'reconnected; the console log resumes where it stopped',
      'green',
    )
  })

  it('offers the archive download only when the registry holds one and the stream is archived', async () => {
    readConsoleLogArchive.mockResolvedValue({
      console_log_stream_id: STREAM_ID, text: 'line', truncated: false, archive_byte_size: 4,
    })
    const wrapper = await mountedPanel({ archived: true })
    deliverConsoleLog(
      statePayload(true, {
        archive_object_key: 'console-log-archives/0b6f/console.log',
        archive_byte_size: 4096,
      }),
    )
    await nextTick()
    const link = wrapper.get('[data-testid="console-log-archive-download"]')
    expect(link.attributes('href')).toBe(
      `/api/v1/logs/download-archive?console_log_stream_id=${STREAM_ID}`,
    )
    // A stream that is never archived (a followed output) offers nothing.
    const followed = await mountedPanel({ archived: false })
    deliverConsoleLog(
      statePayload(true, { archive_object_key: 'console-log-archives/0b6f/console.log' }),
    )
    await nextTick()
    expect(followed.find('[data-testid="console-log-archive-download"]').exists()).toBe(false)
  })

  it('renders a finished stream from its archive, and skips the replay of the same run', async () => {
    readConsoleLogArchive.mockResolvedValue({
      console_log_stream_id: STREAM_ID,
      text: 'first archived line\nsecond archived line',
      truncated: false,
      archive_byte_size: 40,
    })
    await mountedPanel({ archived: true })
    deliverConsoleLog(statePayload(true, {
      outcome: 'CONSOLE_LOG_STREAM_OUTCOME_FAILED',
      final_sequence: 2,
      archive_object_key: 'console-log-archives/0b6f/console.log',
    }))
    // The replay of the same run lands while the archive is being read.
    deliverConsoleLog(chunkPayload(1, ['replayed line']))
    await flushPromises()
    expect(readConsoleLogArchive).toHaveBeenCalledWith(STREAM_ID)
    expect(writeLine).toHaveBeenCalledWith('first archived line')
    expect(writeLine).toHaveBeenCalledWith('second archived line')
    expect(writeLine).not.toHaveBeenCalledWith('replayed line')
    expect(writeNotice).toHaveBeenCalledWith(
      '--- finished: failed (from the archived console log) ---',
      'red',
    )
  })

  it('says why a finished stream has no archive, in the control plane\'s words', async () => {
    const wrapper = await mountedPanel({ archived: true })
    deliverConsoleLog(statePayload(true, {
      outcome: 'CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED',
      archive_unavailable_reason: 'the inference node no longer holds this console log',
    }))
    await nextTick()
    expect(readConsoleLogArchive).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="console-log-archive-message"]').text()).toBe(
      'The archived console log is not available: the inference node no longer holds this console log',
    )
  })

  it('shows the archive read\'s refusal whole', async () => {
    readConsoleLogArchive.mockRejectedValue({
      response: { status: 404, data: { detail: 'This console log has no archive yet; try again in a minute.' } },
    })
    const wrapper = await mountedPanel({ archived: true })
    deliverConsoleLog(statePayload(true, {
      outcome: 'CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED',
      archive_object_key: 'console-log-archives/0b6f/console.log',
    }))
    await flushPromises()
    expect(wrapper.get('[data-testid="console-log-archive-message"]').text()).toBe(
      'The archived console log could not be read: This console log has no archive yet; try again in a minute.',
    )
  })

  it('prefixes each line with the process it came from, dimmed, when the chunk names one', async () => {
    await mountedPanel()
    deliverConsoleLog(statePayload(true))
    deliverConsoleLog(chunkPayload(1, ['INFO: Started server'], { output_source: 'vllm' }))
    deliverConsoleLog(chunkPayload(2, ['plain line']))
    await nextTick()
    expect(writeLine).toHaveBeenCalledWith('\x1b[2m[vllm]\x1b[0m INFO: Started server')
    expect(writeLine).toHaveBeenCalledWith('plain line')
  })

  it('calls a stopped follow stopped, not failed', async () => {
    const wrapper = await mountedPanel()
    deliverConsoleLog(statePayload(true))
    deliverConsoleLog(chunkPayload(1, ['last line'], { stream_finished: 'CONSOLE_LOG_STREAM_OUTCOME_STOPPED' }))
    await nextTick()
    expect(wrapper.find('[data-testid="console-log-status-stopped"]').exists()).toBe(true)
    expect(writeNotice).toHaveBeenCalledWith('--- finished: stopped ---', 'green')
  })
})
