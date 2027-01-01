import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import type {
  ConsoleLogChunkPayload,
  ConsoleLogStreamStatePayload,
} from '@/stores/liveStats'
import {
  GPU_UUID_A,
  inferenceServiceInventoryFixture,
} from '@/testing/inferenceServiceInventoryFixture'
import {
  ERROR_REPORT_ID,
  errorReportInventoryFixture,
  errorReportViewFixture,
} from '@/testing/errorReportFixture'

// One fake socket shared by the mocked module factory. socket.io-client is the only
// thing the store constructs that reaches the network, so it is the only mock: the
// refcount, the resubscribe-on-connect loop and the authentication gate are the
// store's own code and run for real.
const socketHandlers = new Map<string, (payload: unknown) => void>()
// The subscribe parameters ride as the emit's third argument (the console log
// stream channel is the first whose scope is one entity); recorded so the
// per-stream assertions can see them. undefined for the string-form channels,
// which toEqual treats as absent.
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

const readFactsAgain = vi.fn(() => Promise.resolve())
vi.mock('@/composables/useControlPlaneFacts', () => ({
  useControlPlaneFacts: () => ({ readAgain: readFactsAgain }),
}))

async function freshStore() {
  setActivePinia(createPinia())
  socketHandlers.clear()
  emitted.length = 0
  fakeSocket.active = false
  const { useLiveStatsStore } = await import('@/stores/liveStats')
  return useLiveStatsStore()
}

describe('the alerts_summary channel', () => {
  // The navigation bar's live alert count subscribes here. The channel was
  // missing from the refcount map, so `subscribe` counted NaN, never reached 1,
  // and the badge never asked the control plane for its count.
  it('subscribes once for the navigation bar, and unsubscribes on sign-out', async () => {
    const store = await freshStore()
    store.subscribe('alerts_summary')
    expect(emitted).toEqual([{ event: 'subscribe', channel: 'alerts_summary' }])
    store.unsubscribe('alerts_summary')
    expect(emitted[1]).toEqual({ event: 'unsubscribe', channel: 'alerts_summary' })
  })
})

describe('a reconnect', () => {
  it('asks for the control plane version again, because an update restarts the control plane', async () => {
    await freshStore()
    readFactsAgain.mockClear()
    socketHandlers.get('connect')?.(undefined)
    expect(readFactsAgain).not.toHaveBeenCalled()
    socketHandlers.get('disconnect')?.('transport close')
    socketHandlers.get('connect')?.(undefined)
    expect(readFactsAgain).toHaveBeenCalledOnce()
  })
})

describe('the inference_service_inventory channel', () => {
  beforeEach(() => {
    socketHandlers.clear()
    emitted.length = 0
  })

  it('subscribes once however many components ask, and unsubscribes once', async () => {
    const store = await freshStore()
    store.subscribe('inference_service_inventory')
    store.subscribe('inference_service_inventory')
    expect(emitted).toEqual([{ event: 'subscribe', channel: 'inference_service_inventory' }])
    store.unsubscribe('inference_service_inventory')
    expect(emitted).toHaveLength(1)
    store.unsubscribe('inference_service_inventory')
    expect(emitted[1]).toEqual({ event: 'unsubscribe', channel: 'inference_service_inventory' })
  })

  it('resubscribes after a reconnect, because a new sid means empty rooms', async () => {
    const store = await freshStore()
    store.subscribe('inference_service_inventory')
    emitted.length = 0
    socketHandlers.get('connect')?.(undefined)
    expect(emitted).toContainEqual({
      event: 'subscribe',
      channel: 'inference_service_inventory',
    })
  })

  it('keeps a snapshot exactly as the control plane sent it', async () => {
    const store = await freshStore()
    const snapshot = inferenceServiceInventoryFixture()
    socketHandlers.get('inference_service_inventory')?.(snapshot)
    const replica =
      store.inferenceServiceInventory?.inference_nodes_by_id['node-1']
        .inference_service_replicas_by_id['replica-1']
    expect(store.inferenceServiceInventory?.generated_at).toBe('2026-09-06T09:05:01Z')
    expect(replica?.phase).toBe('INFERENCE_SERVICE_REPLICA_PHASE_READY')
    expect(replica?.desired_gpu_allocations[0].gpu_uuid).toBe(GPU_UUID_A)
    expect(replica?.gpu_allocations[0].vram_used_bytes).toBe(61 * 1024 ** 3)
    expect(replica?.port_allocations[0].host_port).toBe(38123)
    expect(replica?.containers[0].state).toBe('CONTAINER_STATE_RUNNING')
  })

  it('starts empty so a component can tell "no snapshot yet" from "no replicas"', async () => {
    const store = await freshStore()
    expect(store.inferenceServiceInventory).toBeNull()
  })
})

describe('the error_report_inventory channel', () => {
  it('subscribes once however many components ask, and unsubscribes once', async () => {
    const store = await freshStore()
    store.subscribe('error_report_inventory')
    store.subscribe('error_report_inventory')
    expect(emitted).toEqual([{ event: 'subscribe', channel: 'error_report_inventory' }])
    store.unsubscribe('error_report_inventory')
    expect(emitted).toHaveLength(1)
    store.unsubscribe('error_report_inventory')
    expect(emitted[1]).toEqual({ event: 'unsubscribe', channel: 'error_report_inventory' })
  })

  it('starts null so a page can tell "no snapshot yet" from "nothing has failed"', async () => {
    const store = await freshStore()
    expect(store.errorReportInventory).toBeNull()
  })

  it('keeps the rows exactly as the control plane sent them', async () => {
    const store = await freshStore()
    socketHandlers.get('error_report_inventory')?.(errorReportInventoryFixture([
      errorReportViewFixture({ occurrence_count: 4 }),
    ]))
    const row = store.errorReportInventory?.error_reports[0]
    expect(store.errorReportInventory?.generated_at).toBe('2026-09-06T09:05:01Z')
    expect(row?.error_report_id).toBe(ERROR_REPORT_ID)
    expect(row?.occurrence_count).toBe(4)
    expect(row?.package_files[1].description).toBe(
      'The last fifteen minutes of the control plane log, redacted',
    )
    expect(row?.error.message).toContain('violates foreign key constraint')
  })
})

describe('the console_log_stream channel', () => {
  beforeEach(() => {
    socketHandlers.clear()
    emitted.length = 0
  })

  const STREAM_ID = '0b6f60d1-93b1-4e8f-8b0e-30cb2f38d0a3'

  function chunkPayload(sequence: number, lines: string[], extra: Partial<ConsoleLogChunkPayload> = {}) {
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

  function statePayload(exists: boolean, extra: Partial<ConsoleLogStreamStatePayload> = {}) {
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

  it('subscribes per stream with the id as parameters, refcounted per stream', async () => {
    const store = await freshStore()
    store.subscribeConsoleLogStream(STREAM_ID)
    store.subscribeConsoleLogStream(STREAM_ID)
    expect(emitted).toEqual([
      {
        event: 'subscribe',
        channel: 'console_log_stream',
        parameters: { console_log_stream_id: STREAM_ID },
      },
    ])
    store.unsubscribeConsoleLogStream(STREAM_ID)
    expect(emitted).toHaveLength(1)
    store.unsubscribeConsoleLogStream(STREAM_ID)
    expect(emitted[1]).toEqual({
      event: 'unsubscribe',
      channel: 'console_log_stream',
      parameters: { console_log_stream_id: STREAM_ID },
    })
  })

  it('keeps the view after the last unsubscribe, so a remount holds its history', async () => {
    const store = await freshStore()
    store.subscribeConsoleLogStream(STREAM_ID)
    socketHandlers.get('console_log_stream')?.(chunkPayload(1, ['Starting the update']))
    store.unsubscribeConsoleLogStream(STREAM_ID)
    const view = store.consoleLogStreamViews.get(STREAM_ID)
    expect(view?.lastSequence).toBe(1)
    expect(view?.chunks.map((chunk) => chunk.lines[0])).toEqual(['Starting the update'])
  })

  it('evicts the oldest closed views but keeps shared streams and recently reopened history', async () => {
    const store = await freshStore()
    const closeAfterReading = (id: string) => {
      store.subscribeConsoleLogStream(id)
      socketHandlers.get('console_log_stream')?.(chunkPayload(1, [id], { console_log_stream_id: id }))
      store.unsubscribeConsoleLogStream(id)
    }
    store.subscribeConsoleLogStream(STREAM_ID)
    store.subscribeConsoleLogStream(STREAM_ID)
    store.unsubscribeConsoleLogStream(STREAM_ID)
    closeAfterReading('a')
    closeAfterReading('b')
    for (let index = 0; index < 62; index++) closeAfterReading(String(index))
    store.subscribeConsoleLogStream('a')
    expect(store.consoleLogStreamViews.get('a')?.chunks[0].lines).toEqual(['a'])
    store.unsubscribeConsoleLogStream('a')
    closeAfterReading('newest')

    expect(store.consoleLogStreamViews.size).toBe(65)
    expect(store.consoleLogStreamViews.has('b')).toBe(false)
    expect(store.consoleLogStreamViews.has('a')).toBe(true)
    socketHandlers.get('console_log_stream')?.(chunkPayload(1, ['still live']))
    expect(store.consoleLogStreamViews.get(STREAM_ID)?.lastSequence).toBe(1)
    emitted.length = 0
    socketHandlers.get('connect')?.(undefined)
    expect(emitted).toEqual([{
      event: 'subscribe', channel: 'console_log_stream', parameters: { console_log_stream_id: STREAM_ID },
    }])

    // Late delivery cannot recreate an evicted view. A new subscription can replay it.
    const replay = chunkPayload(1, ['replay'], { console_log_stream_id: 'b' })
    socketHandlers.get('console_log_stream')?.(replay)
    expect(store.consoleLogStreamViews.has('b')).toBe(false)
    store.subscribeConsoleLogStream('b')
    socketHandlers.get('console_log_stream')?.(replay)
    expect(store.consoleLogStreamViews.get('b')?.chunks[0].lines).toEqual(['replay'])
  })

  it('enforces 64 MiB across closed views, including late chunks, without charging active viewers', async () => {
    const store = await freshStore()
    // 96,000 UTF-8 bytes of text per chunk, within the 64 lines of 500 characters limit.
    const lines = Array<string>(64).fill('界'.repeat(500))
    function append(id: string, start: number, end: number) {
      for (let sequence = start; sequence <= end; sequence++) {
        socketHandlers.get('console_log_stream')?.(chunkPayload(sequence, lines, { console_log_stream_id: id }))
      }
    }
    for (const id of ['first', 'second']) {
      store.subscribeConsoleLogStream(id)
      append(id, 1, 40)
      store.unsubscribeConsoleLogStream(id)
    }
    store.subscribeConsoleLogStream('large')
    append('large', 1, 680)
    expect(store.consoleLogStreamViews.size).toBe(3)
    // 680 chunks fit, but even one older 40-chunk view would put the total over budget.
    store.unsubscribeConsoleLogStream('large')
    expect([...store.consoleLogStreamViews.keys()]).toEqual(['large'])

    store.subscribeConsoleLogStream('large')
    store.subscribeConsoleLogStream('recent')
    append('recent', 1, 40)
    store.unsubscribeConsoleLogStream('recent')
    expect(store.consoleLogStreamViews.size).toBe(2)
    store.unsubscribeConsoleLogStream('large')
    store.subscribeConsoleLogStream('small')
    store.unsubscribeConsoleLogStream('small')
    // A late delivery makes this stream too big to cache even on its own.
    append('large', 681, 700)
    expect([...store.consoleLogStreamViews.keys()]).toEqual(['small'])
  })

  it('records the state and the chunks, and skips replayed duplicates by sequence', async () => {
    const store = await freshStore()
    store.subscribeConsoleLogStream(STREAM_ID)
    const consoleLogStream = socketHandlers.get('console_log_stream')
    consoleLogStream?.(statePayload(false))
    consoleLogStream?.(chunkPayload(1, ['Starting the update']))
    consoleLogStream?.(chunkPayload(2, ['47% |███ | 32 MiB/s']))
    // A reconnect replays the whole window: sequences already seen are
    // duplicates, skipped so the terminal keeps its place.
    consoleLogStream?.(statePayload(true))
    consoleLogStream?.(chunkPayload(1, ['Starting the update']))
    consoleLogStream?.(chunkPayload(2, ['47% |███ | 32 MiB/s']))
    consoleLogStream?.(chunkPayload(3, ['Done'], { stream_finished: 'CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED' }))

    const view = store.consoleLogStreamViews.get(STREAM_ID)
    expect(view?.state?.exists).toBe(true)
    expect(view?.lastSequence).toBe(3)
    expect(view?.chunks).toHaveLength(3)
  })

  it('re-arms per-stream subscriptions on reconnect with their parameters', async () => {
    const store = await freshStore()
    store.subscribeConsoleLogStream(STREAM_ID)
    emitted.length = 0
    socketHandlers.get('connect')?.(undefined)
    expect(emitted).toContainEqual({
      event: 'subscribe',
      channel: 'console_log_stream',
      parameters: { console_log_stream_id: STREAM_ID },
    })
  })

  it('drops chunks for a stream no view holds, benignly', async () => {
    const store = await freshStore()
    // No subscribe: no view. A room emission that outlived the last
    // unsubscribe is dropped, and the store stays quiet.
    expect(() => {
      socketHandlers.get('console_log_stream')?.(chunkPayload(1, ['a late line']))
    }).not.toThrow()
    expect(store.consoleLogStreamViews.size).toBe(0)
  })

  it('bounds a view at the server window size, dropping the oldest chunks', async () => {
    const store = await freshStore()
    store.subscribeConsoleLogStream(STREAM_ID)
    const consoleLogStream = socketHandlers.get('console_log_stream')
    for (let sequence = 1; sequence <= 2005; sequence++) {
      consoleLogStream?.(chunkPayload(sequence, [`line ${sequence}`]))
    }
    const view = store.consoleLogStreamViews.get(STREAM_ID)
    expect(view?.chunks.length).toBe(2000)
    expect(view?.chunks[0].sequence).toBe(6)
    expect(view?.lastSequence).toBe(2005)
    const state = statePayload(true)
    consoleLogStream?.(statePayload(false))
    consoleLogStream?.(state)
    consoleLogStream?.(chunkPayload(2005, ['ignored duplicate']))
    const encoder = new TextEncoder()
    const retained = [state, ...view!.chunks]
    const bytes = retained.reduce((total, record) => total + encoder.encode(JSON.stringify(record)).byteLength, 0)
    expect(view?.payloadBytes).toBe(bytes)
  })
})


describe('the live chart channels', () => {
  // The Servers and APIs pages pick a window; the subscription carries it, and
  // picking another one re-sends the subscription so the server moves this
  // socket to that window's room.
  it('subscribes without a window until the page names one', async () => {
    const store = await freshStore()
    store.subscribe('api_gateway_sparklines')
    expect(emitted).toEqual([{ event: 'subscribe', channel: 'api_gateway_sparklines' }])
  })

  it('carries the named window, and re-subscribes when it changes', async () => {
    const store = await freshStore()
    store.setChartWindowMinutes('inference_node_usage_history', 10)
    store.subscribe('inference_node_usage_history')
    expect(emitted).toEqual([
      {
        event: 'subscribe',
        channel: 'inference_node_usage_history',
        parameters: { window_minutes: 10 },
      },
    ])

    store.setChartWindowMinutes('inference_node_usage_history', 3)
    expect(emitted[1]).toEqual({
      event: 'subscribe',
      channel: 'inference_node_usage_history',
      parameters: { window_minutes: 3 },
    })

    // The same window again sends nothing.
    store.setChartWindowMinutes('inference_node_usage_history', 3)
    expect(emitted).toHaveLength(2)
  })

  it('keeps request detail opt-in when switching time windows', async () => {
    const store = await freshStore()
    const channel = 'api_gateway_sparklines'
    store.setTokenExperience(true)
    store.subscribe(channel)
    expect(emitted).toEqual([{ event: 'subscribe', channel, parameters: { include_token_experience: true } }])
    store.setChartWindowMinutes(channel, 10)
    expect(emitted[1]).toEqual({
      event: 'subscribe', channel, parameters: { include_token_experience: true, window_minutes: 10 },
    })
    store.setTokenExperience(false)
    expect(emitted[2]).toEqual({ event: 'subscribe', channel, parameters: { window_minutes: 10 } })
  })

  it('keeps each page\'s window apart', async () => {
    const store = await freshStore()
    store.setChartWindowMinutes('inference_node_usage_history', 15)
    store.subscribe('api_gateway_sparklines')
    expect(emitted).toEqual([{ event: 'subscribe', channel: 'api_gateway_sparklines' }])
  })

  it('does not subscribe for a window change while nobody watches', async () => {
    const store = await freshStore()
    store.setChartWindowMinutes('api_gateway_sparklines', 10)
    expect(emitted).toEqual([])
  })
})

describe('a refused subscription', () => {
  // The control plane answers a subscription it will not serve (a channel it does
  // not carry, a permission the account lacks) with subscription_refused and joins
  // no room. The store keeps the reason per channel, so a page can say why it has
  // nothing, and the channel's next subscription clears it.
  it('keeps the reason per channel and says it in the console', async () => {
    const store = await freshStore()
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => undefined)
    store.subscribe('error_report_inventory')
    socketHandlers.get('subscription_refused')?.({
      channel: 'error_report_inventory',
      reason: 'This live view needs the permission error-reports:read, which your account does not hold.',
    })
    expect(store.subscriptionRefusals.error_report_inventory).toContain('error-reports:read')
    expect(consoleError.mock.calls.some((call) => String(call[0]).includes('error-reports:read'))).toBe(true)
  })

  it('clears the reason when the channel is subscribed again', async () => {
    const store = await freshStore()
    vi.spyOn(console, 'error').mockImplementation(() => undefined)
    socketHandlers.get('subscription_refused')?.({ channel: 'alerts_summary', reason: '___probe___ refused' })
    expect(store.subscriptionRefusals.alerts_summary).toBe('___probe___ refused')
    store.subscribe('alerts_summary')
    expect(store.subscriptionRefusals.alerts_summary).toBeUndefined()
  })
})
