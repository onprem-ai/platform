import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'
import * as maplibregl from 'maplibre-gl'
import LocationsPage from '@/pages/LocationsPage.vue'
import { reportCrash } from '@/utils/crashHandlers'

// happy-dom offers no WebGL, so MapLibre is replaced by a fake whose events the test fires.
type Handler = (event: { error?: Error }) => void
interface FakeMarker {
  element: HTMLElement
  lngLat: [number, number] | null
  removed: boolean
}
const fake = vi.hoisted(() => ({
  handlers: new Map<string, Handler>(),
  options: null as Record<string, unknown> | null,
  removed: false,
  throwOnCreate: null as Error | null,
  workerUrl: null as string | null,
  markers: [] as FakeMarker[],
  sources: new Map<string, { data: unknown }>(),
  layers: [] as Record<string, unknown>[],
  fitted: null as unknown,
}))

vi.mock('axios', () => ({ default: { get: vi.fn() } }))
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: vi.fn(), currentRoute: { value: { path: '/locations' } } }),
  RouterLink: { props: ['to'], template: '<a :href="to"><slot /></a>' },
}))
vi.mock('@/utils/crashHandlers', () => ({
  reportCrash: vi.fn(() => ({ errorReportId: 'err-locations-1', repeat: false, stored: Promise.resolve(null) })),
}))
vi.mock('maplibre-gl/dist/maplibre-gl.css', () => ({}))
vi.mock('maplibre-gl/dist/maplibre-gl-worker.mjs?url', () => ({ default: '/assets/maplibre-gl-worker.mjs' }))
vi.mock('maplibre-gl', () => {
  class FakeMap {
    constructor(options: Record<string, unknown>) {
      if (fake.throwOnCreate !== null) throw fake.throwOnCreate
      fake.options = options
    }
    addControl() {
      return this
    }
    on(name: string, handler: Handler) {
      fake.handlers.set(name, handler)
      return this
    }
    remove() {
      fake.removed = true
    }
    getSource(id: string) {
      const source = fake.sources.get(id)
      return source === undefined ? undefined : { setData: (data: unknown) => (source.data = data) }
    }
    addSource(id: string, spec: { data: unknown }) {
      fake.sources.set(id, { data: spec.data })
    }
    addLayer(layer: Record<string, unknown>) {
      fake.layers.push(layer)
    }
    fitBounds(bounds: unknown) {
      fake.fitted = bounds
    }
  }
  class Marker {
    state: FakeMarker
    constructor(options: { element: HTMLElement }) {
      this.state = { element: options.element, lngLat: null, removed: false }
      fake.markers.push(this.state)
    }
    setLngLat(lngLat: [number, number]) {
      this.state.lngLat = lngLat
      return this
    }
    setPopup() {
      return this
    }
    addTo() {
      return this
    }
    remove() {
      this.state.removed = true
    }
  }
  class Popup {
    setText() {
      return this
    }
  }
  class LngLatBounds {
    points: [number, number][] = []
    extend(point: [number, number]) {
      this.points.push(point)
      return this
    }
  }
  class NavigationControl {}
  class AJAXError extends Error {}
  class GPUInitializationError extends Error {}
  function setWorkerUrl(url: string) {
    fake.workerUrl = url
  }
  return { Map: FakeMap, Marker, Popup, LngLatBounds, NavigationControl, AJAXError, GPUInitializationError, setWorkerUrl }
})

// The fake's error classes take a message only; the real constructors take more.
type ErrorClass = new (message: string) => Error
const AJAXError = maplibregl.AJAXError as unknown as ErrorClass
const GPUInitializationError = maplibregl.GPUInitializationError as unknown as ErrorClass

function fire(name: string, event: { error?: Error } = {}) {
  fake.handlers.get(name)?.(event)
}

function ipLocation(latitude: number, longitude: number, city: string | null) {
  return { latitude, longitude, city, country_code: 'CH', source: 'ip_geolocation', located_at: '2026-11-02T12:00:00Z' }
}

const LOCATIONS = {
  requester: { address: '203.0.113.42', location: ipLocation(47.69, 8.63, 'Schaffhausen'), no_location_reason: null, error_report_id: null },
  control_plane_nodes: [
    { control_plane_node_id: 'cp-1', hostname: 'cp-1', location: ipLocation(47.37, 8.54, 'Zurich'), no_location_reason: null, error_report_id: null },
  ],
  inference_nodes: [
    { inference_node_id: 'n-1', display_name: 'gpu-a', operator_connection_status: 'connected', location: ipLocation(46.2, 6.14, 'Geneva'), no_location_reason: null, error_report_id: null },
    { inference_node_id: 'n-2', display_name: 'gpu-b', operator_connection_status: 'lost', location: ipLocation(48.1, 11.6, null), no_location_reason: null, error_report_id: null },
    { inference_node_id: 'n-3', display_name: 'gpu-c', operator_connection_status: 'connected', location: null, no_location_reason: 'The control plane cannot reach the license server.', error_report_id: 'err-geo-7' },
  ],
}

describe('LocationsPage', () => {
  beforeEach(() => {
    fake.handlers.clear()
    fake.options = null
    fake.removed = false
    fake.throwOnCreate = null
    fake.markers = []
    fake.sources.clear()
    fake.layers = []
    fake.fitted = null
    vi.mocked(axios.get).mockReset().mockResolvedValue({ data: LOCATIONS })
  })
  afterEach(() => {
    vi.clearAllMocks()
    document.body.innerHTML = ''
  })

  it('draws the dark map and shows a spinner until it has loaded', async () => {
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    expect(fake.options?.style).toBe('https://tiles.openfreemap.org/styles/dark')
    // The bundled worker's address, set before the first map: MapLibre cannot find it itself.
    expect(fake.workerUrl).toBe('/assets/maplibre-gl-worker.mjs')
    expect(wrapper.find('[data-testid="locations-loading"]').exists()).toBe(true)
    fire('load')
    await wrapper.vm.$nextTick()
    expect(wrapper.find('[data-testid="locations-loading"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="locations-error"]').exists()).toBe(false)
    wrapper.unmount()
    expect(fake.removed).toBe(true)
  })

  it('shows a spinner in the list until the control plane answers', async () => {
    let answer: (value: unknown) => void = () => undefined
    vi.mocked(axios.get).mockReturnValue(new Promise((resolve) => (answer = resolve)))
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    expect(wrapper.find('[data-testid="locations-locations-loading"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="locations-locations-list"]').exists()).toBe(false)
    answer({ data: LOCATIONS })
    await flushPromises()
    expect(wrapper.find('[data-testid="locations-locations-loading"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="locations-locations-list"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('draws a marker per located place and a line per connection, styled by its status', async () => {
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    await flushPromises()
    expect(axios.get).toHaveBeenCalledWith('/api/v1/locations/list')
    // Nothing is drawn before the map's style has loaded.
    expect(fake.markers).toHaveLength(0)
    fire('load')
    await flushPromises()
    expect(fake.markers.map((marker) => marker.element.dataset.testid)).toEqual([
      'locations-marker-requester',
      'locations-marker-control-plane-cp-1',
      'locations-marker-inference-node-n-1',
      'locations-marker-inference-node-n-2',
    ])
    expect(fake.markers[0].lngLat).toEqual([8.63, 47.69])
    const lines = fake.sources.get('locations-connections')?.data as {
      features: { properties: { color: string; dashed: boolean }; geometry: { coordinates: number[][] } }[]
    }
    expect(lines.features.map((feature) => feature.properties)).toEqual([
      { color: '#ffffff', dashed: false },
      { color: '#ffffff', dashed: false },
      { color: '#6b6b6b', dashed: true },
    ])
    // The browser's line runs to the control plane; the others run from it.
    expect(lines.features[0].geometry.coordinates).toEqual([[8.63, 47.69], [8.54, 47.37]])
    expect(lines.features[1].geometry.coordinates).toEqual([[8.54, 47.37], [6.14, 46.2]])
    expect(fake.fitted).not.toBeNull()
    wrapper.unmount()
  })

  it('lists every place, and the reason with its error report for one without a location', async () => {
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    await flushPromises()
    const list = wrapper.get('[data-testid="locations-locations-list"]').text()
    expect(list).toContain('203.0.113.42')
    expect(list).toContain('Schaffhausen, CH')
    expect(list).toContain('approximate (from IP address)')
    expect(list).toContain('Connection lost')
    const reason = wrapper.get('[data-testid="locations-place-reason-inference-node-n-3"]')
    expect(reason.text()).toContain('cannot reach the license server')
    expect(reason.text()).toContain('err-geo-7')
    expect(reason.get('a').attributes('href')).toContain('err-geo-7')
    wrapper.unmount()
  })

  it('names the reason when the locations cannot be read', async () => {
    vi.mocked(axios.get).mockRejectedValue({
      isAxiosError: true,
      message: 'Request failed',
      response: { status: 503, data: { detail: 'The database is not reachable.', error_report_id: 'err-db-2' } },
    })
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    await flushPromises()
    expect(wrapper.get('[data-testid="locations-locations-error"]').text()).toContain('The database is not reachable.')
    wrapper.unmount()
  })

  it('names the address to check when the map cannot be downloaded, with no error report', async () => {
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    fire('error', { error: new AJAXError('Failed to fetch') })
    await wrapper.vm.$nextTick()
    const text = wrapper.get('[data-testid="locations-error"]').text()
    expect(text).toContain('Failed to fetch')
    expect(text).toContain('tiles.openfreemap.org')
    expect(reportCrash).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('reports a failure of the map itself as a defect and names the report id', async () => {
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    const thrown = new Error('Worker failed to load. Check that the worker URL is correct.')
    fire('error', { error: thrown })
    await wrapper.vm.$nextTick()
    const text = wrapper.get('[data-testid="locations-error"]').text()
    expect(text).toContain('Worker failed to load')
    expect(text).toContain('err-locations-1')
    expect(text).not.toContain('tiles.openfreemap.org')
    expect(reportCrash).toHaveBeenCalledWith(thrown, expect.objectContaining({ stage: 'map load' }), expect.anything())
    wrapper.unmount()
  })

  it('keeps the drawn map when a later tile fails', async () => {
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    fire('load')
    fire('error', { error: new AJAXError('tile 404') })
    await wrapper.vm.$nextTick()
    expect(wrapper.find('[data-testid="locations-error"]').exists()).toBe(false)
    expect(reportCrash).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('names WebGL when the browser cannot draw the map', async () => {
    fake.throwOnCreate = new GPUInitializationError('Failed to initialize WebGL')
    const wrapper = mount(LocationsPage, { attachTo: document.body })
    await wrapper.vm.$nextTick()
    const text = wrapper.get('[data-testid="locations-error"]').text()
    expect(text).toContain('Failed to initialize WebGL')
    expect(text).toContain('hardware acceleration')
    expect(reportCrash).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
