<!-- src/pages/LocationsPage.vue -->
<template>
  <!-- The full viewport height less the app's own padding around the page (py-8: 2rem
       above and below), so the map fills the window. md:hidden's menu bar takes more on
       a narrow screen; dvh follows the mobile browser's bars. -->
  <div class="flex flex-col h-[calc(100dvh-4rem)] max-md:h-[calc(100dvh-7.25rem)] min-h-[24rem]">
    <div class="flex items-center gap-2 mb-4">
      <MapIcon class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Locations</h1>
    </div>
    <div class="flex flex-1 min-h-0 gap-4 max-lg:flex-col">
      <div class="relative flex-1 min-h-[16rem] overflow-hidden rounded-md border bg-[rgb(12,12,12)]">
        <!-- MapLibre's own CSS sets its container to position: relative, which wins over a
             Tailwind utility on the same element; an absolute wrapper gives it its size. -->
        <div class="absolute inset-0">
          <div ref="mapContainer" class="h-full w-full" data-testid="locations-map" />
        </div>
        <div
          v-if="mapState === 'loading'"
          class="absolute inset-0 flex items-center justify-center"
        >
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="locations-loading" />
        </div>
        <div
          v-else-if="mapState === 'failed'"
          class="absolute inset-0 flex items-center justify-center p-6"
        >
          <p class="max-w-md text-sm text-destructive" data-testid="locations-error">{{ failure }}</p>
        </div>
        <!-- The legend of the line colors. -->
        <div
          class="absolute bottom-2 left-2 rounded border border-white/10 bg-black/70 px-2.5 py-1.5 text-[11px] text-neutral-300 space-y-1"
          data-testid="locations-legend"
        >
          <div class="flex items-center gap-2">
            <svg width="22" height="4" aria-hidden="true"><line x1="0" y1="2" x2="22" y2="2" stroke="#ffffff" stroke-width="2" /></svg>
            Connected
          </div>
          <div class="flex items-center gap-2">
            <svg width="22" height="4" aria-hidden="true"><line x1="0" y1="2" x2="22" y2="2" stroke="#ffffff" stroke-width="2" stroke-dasharray="4 3" /></svg>
            Updating
          </div>
          <div class="flex items-center gap-2">
            <svg width="22" height="4" aria-hidden="true"><line x1="0" y1="2" x2="22" y2="2" stroke="#6b6b6b" stroke-width="2" stroke-dasharray="4 3" /></svg>
            Not connected
          </div>
        </div>
      </div>

      <!-- Every place the map knows, with its location or the reason it has none. -->
      <aside
        class="w-80 max-lg:w-full shrink-0 overflow-y-auto rounded-md border p-3 text-sm"
        data-testid="locations-locations"
      >
        <div
          v-if="locations === null && locationsFailure === null"
          class="flex justify-center py-4"
        >
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="locations-locations-loading" />
        </div>
        <ApiFailureMessage
          v-else-if="locationsFailure !== null"
          :failure="locationsFailure"
          class="text-destructive"
          data-testid="locations-locations-error"
        />
        <ul v-else class="space-y-3" data-testid="locations-locations-list">
          <li
            v-for="place in places"
            :key="place.key"
            :data-testid="`locations-place-${place.key}`"
          >
            <div class="flex items-center gap-2">
              <span
                class="inline-flex shrink-0 items-center justify-center rounded-full border-2"
                :class="place.kind === 'inference_node' ? 'h-3 w-3 border-white/80' : 'h-3.5 w-3.5 border-white'"
                aria-hidden="true"
              >
                <span class="h-1 w-1 rounded-full bg-white" />
              </span>
              <span class="font-medium truncate">{{ place.name }}</span>
              <span class="text-xs text-muted-foreground">{{ place.kindLabel }}</span>
            </div>
            <div class="ml-5 text-xs text-muted-foreground">
              <template v-if="place.location !== null">
                {{ placeText(place.location) }}
                <span>· {{ sourceText(place.location) }}</span>
              </template>
              <ApiFailureMessage
                v-else
                :failure="{ message: place.noLocationReason ?? '', errorReportId: place.errorReportId }"
                :data-testid="`locations-place-reason-${place.key}`"
              />
              <div v-if="place.connectionLabel !== null">{{ place.connectionLabel }}</div>
            </div>
          </li>
        </ul>
      </aside>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * The Locations page, behind the `locations` beta feature (Configuration -> Beta features).
 *
 * A dark grayscale world map drawn by MapLibre GL JS from OpenFreeMap's `dark` style
 * (OpenStreetMap data, no API key). The browser loads the style and its vector tiles
 * from tiles.openfreemap.org, so the map needs internet access from the browser; a
 * self-hosted tile file for networks without it is a later step.
 *
 * On it, the places GET /api/v1/locations/list answers: this browser, each
 * control-plane machine and each inference node, each a circle with a dot, joined by the
 * connections they make (the browser to the control plane, the control plane to each
 * inference node). The line to an inference node shows its connection. The list beside
 * the map names every place, and for one without a location the control plane's reason.
 */
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { useRouter } from 'vue-router'
import axios from 'axios'
import { Loader2, Map as MapIcon } from 'lucide-vue-next'
import * as maplibregl from 'maplibre-gl'
import 'maplibre-gl/dist/maplibre-gl.css'
// MapLibre draws in a Web Worker shipped as a file of its own. It finds that file next to
// its own module, which bundling moves, so the bundle's address of the worker is set here.
import maplibreWorkerUrl from 'maplibre-gl/dist/maplibre-gl-worker.mjs?url'
import type { Feature, FeatureCollection, LineString } from 'geojson'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { reportCrash } from '@/utils/crashHandlers'
import { apiFailureOf, type ApiFailure } from '@/utils/error'

maplibregl.setWorkerUrl(maplibreWorkerUrl)

const MAP_STYLE_URL = 'https://tiles.openfreemap.org/styles/dark'
const LOCATIONS_PATH = '/api/v1/locations/list'
const CONNECTIONS_SOURCE = 'locations-connections'

/** Mirrors the control plane's `MapLocation`. */
interface MapLocation {
  latitude: number
  longitude: number
  city: string | null
  country_code: string | null
  source: 'ip_geolocation' | 'manual'
  located_at: string | null
}

/** Mirrors the control plane's `LocationListResponse`. */
interface LocationListResponse {
  requester: {
    address: string | null
    location: MapLocation | null
    no_location_reason: string | null
    error_report_id: string | null
  }
  control_plane_nodes: {
    control_plane_node_id: string
    hostname: string
    location: MapLocation | null
    no_location_reason: string | null
    error_report_id: string | null
  }[]
  inference_nodes: {
    inference_node_id: string
    display_name: string
    operator_connection_status: string
    location: MapLocation | null
    no_location_reason: string | null
    error_report_id: string | null
  }[]
}

type PlaceKind = 'requester' | 'control_plane_node' | 'inference_node'

interface Place {
  key: string
  kind: PlaceKind
  kindLabel: string
  name: string
  location: MapLocation | null
  noLocationReason: string | null
  errorReportId: string | null
  /** The inference node's connection, for the list; null for the other kinds. */
  connectionStatus: string | null
  connectionLabel: string | null
}

const CONNECTION_LABELS: Record<string, string> = {
  connected: 'Connected',
  degraded: 'Connected, degraded',
  reconnecting: 'Reconnecting',
  updating: 'Updating',
  update_failed: 'Update failed',
  disconnected: 'Disconnected',
  lost: 'Connection lost',
}

const mapContainer = ref<HTMLDivElement | null>(null)
const map = shallowRef<maplibregl.Map | null>(null)
const mapState = ref<'loading' | 'ready' | 'failed'>('loading')
const failure = ref<string | null>(null)
const locations = ref<LocationListResponse | null>(null)
const locationsFailure = ref<ApiFailure | null>(null)
const router = useRouter()
let markers: maplibregl.Marker[] = []

const places = computed<Place[]>(() => {
  const answer = locations.value
  if (answer === null) return []
  return [
    {
      key: 'requester',
      kind: 'requester',
      kindLabel: 'You',
      name: answer.requester.address ?? 'This browser',
      location: answer.requester.location,
      noLocationReason: answer.requester.no_location_reason,
      errorReportId: answer.requester.error_report_id,
      connectionStatus: null,
      connectionLabel: null,
    },
    ...answer.control_plane_nodes.map((node): Place => ({
      key: `control-plane-${node.control_plane_node_id}`,
      kind: 'control_plane_node',
      kindLabel: 'Control plane',
      name: node.hostname,
      location: node.location,
      noLocationReason: node.no_location_reason,
      errorReportId: node.error_report_id,
      connectionStatus: null,
      connectionLabel: null,
    })),
    ...answer.inference_nodes.map((node): Place => ({
      key: `inference-node-${node.inference_node_id}`,
      kind: 'inference_node',
      kindLabel: 'Inference node',
      name: node.display_name,
      location: node.location,
      noLocationReason: node.no_location_reason,
      errorReportId: node.error_report_id,
      connectionStatus: node.operator_connection_status,
      connectionLabel: CONNECTION_LABELS[node.operator_connection_status] ?? node.operator_connection_status,
    })),
  ]
})

function placeText(location: MapLocation): string {
  const parts = [location.city, location.country_code].filter((part): part is string => part !== null)
  return parts.length > 0 ? parts.join(', ') : `${location.latitude.toFixed(2)}, ${location.longitude.toFixed(2)}`
}

function sourceText(location: MapLocation): string {
  return location.source === 'manual' ? 'set by hand' : 'approximate (from IP address)'
}

/** The line style of one connection: white when it works, gray and dashed when not. */
function lineStyleOf(connectionStatus: string | null): { color: string; dashed: boolean } {
  if (connectionStatus === null || connectionStatus === 'connected' || connectionStatus === 'degraded') {
    return { color: '#ffffff', dashed: false }
  }
  if (connectionStatus === 'updating' || connectionStatus === 'reconnecting') {
    return { color: '#ffffff', dashed: true }
  }
  return { color: '#6b6b6b', dashed: true }
}

function lngLatOf(location: MapLocation): [number, number] {
  return [location.longitude, location.latitude]
}

/** The connections as GeoJSON lines: the browser to the control plane, the control plane
 * to each inference node. Only places with a location take part. */
function connectionLines(): FeatureCollection<LineString> {
  const controlPlane = places.value.find((place) => place.kind === 'control_plane_node' && place.location !== null)
  const features: Feature<LineString>[] = []
  if (controlPlane?.location == null) return { type: 'FeatureCollection', features }
  const hub = lngLatOf(controlPlane.location)
  for (const place of places.value) {
    if (place.location === null || place.kind === 'control_plane_node') continue
    const style = lineStyleOf(place.connectionStatus)
    features.push({
      type: 'Feature',
      properties: { color: style.color, dashed: style.dashed },
      geometry: {
        type: 'LineString',
        coordinates: place.kind === 'requester' ? [lngLatOf(place.location), hub] : [hub, lngLatOf(place.location)],
      },
    })
  }
  return { type: 'FeatureCollection', features }
}

function markerElement(place: Place): HTMLElement {
  const size = place.kind === 'inference_node' ? 14 : place.kind === 'control_plane_node' ? 20 : 16
  const ring = document.createElement('div')
  ring.dataset.testid = `locations-marker-${place.key}`
  ring.style.cssText =
    `width:${size}px;height:${size}px;border-radius:9999px;border:2px solid #ffffff;` +
    'background:rgba(12,12,12,0.85);display:flex;align-items:center;justify-content:center;' +
    'box-shadow:0 0 0 1px rgba(0,0,0,0.6);cursor:default;'
  const dot = document.createElement('div')
  dot.style.cssText = 'width:4px;height:4px;border-radius:9999px;background:#ffffff;'
  ring.appendChild(dot)
  return ring
}

function popupText(place: Place, location: MapLocation): string {
  const lines = [`${place.name} (${place.kindLabel})`, placeText(location), sourceText(location)]
  if (place.connectionLabel !== null) lines.push(place.connectionLabel)
  return lines.join('\n')
}

/** Draw the places and their connections on a map whose style has loaded. */
function drawPlaces(target: maplibregl.Map): void {
  for (const marker of markers) marker.remove()
  markers = []
  const located = places.value.filter((place) => place.location !== null)
  for (const place of located) {
    const location = place.location as MapLocation
    const popup = new maplibregl.Popup({ closeButton: false, offset: 12, className: 'locations-popup' })
    popup.setText(popupText(place, location))
    const marker = new maplibregl.Marker({ element: markerElement(place) })
      .setLngLat(lngLatOf(location))
      .setPopup(popup)
      .addTo(target)
    markers.push(marker)
  }
  const lines = connectionLines()
  const source = target.getSource(CONNECTIONS_SOURCE) as maplibregl.GeoJSONSource | undefined
  if (source === undefined) {
    target.addSource(CONNECTIONS_SOURCE, { type: 'geojson', data: lines })
    target.addLayer({
      id: 'locations-connections-solid',
      type: 'line',
      source: CONNECTIONS_SOURCE,
      filter: ['==', ['get', 'dashed'], false],
      paint: { 'line-color': ['get', 'color'], 'line-width': 1.5, 'line-opacity': 0.9 },
    })
    target.addLayer({
      id: 'locations-connections-dashed',
      type: 'line',
      source: CONNECTIONS_SOURCE,
      filter: ['==', ['get', 'dashed'], true],
      paint: {
        'line-color': ['get', 'color'],
        'line-width': 1.5,
        'line-opacity': 0.9,
        'line-dasharray': [2, 2],
      },
    })
  } else {
    source.setData(lines)
  }
  if (located.length > 0) {
    const bounds = new maplibregl.LngLatBounds()
    for (const place of located) bounds.extend(lngLatOf(place.location as MapLocation))
    target.fitBounds(bounds, { padding: 80, maxZoom: 6, duration: 0 })
  }
}

watch([locations, mapState], () => {
  if (map.value !== null && mapState.value === 'ready' && locations.value !== null) {
    drawPlaces(map.value)
  }
})

async function readLocations(): Promise<void> {
  try {
    const { data } = await axios.get<LocationListResponse>(LOCATIONS_PATH)
    locations.value = data
  } catch (error) {
    locationsFailure.value = apiFailureOf(error, 'The locations could not be read')
  }
}

function failWith(reason: string): void {
  mapState.value = 'failed'
  failure.value = reason
}

function messageOf(error: unknown): string {
  return error instanceof Error && error.message !== '' ? error.message : String(error)
}

/** A failure no reload or setting fixes (the map's own code, its worker): a defect, so it
 * writes an error report and the page names its id. */
function failWithDefect(error: unknown, stage: string): void {
  const crash = reportCrash(error, { stage, component: 'LocationsPage' }, router)
  failWith(
    `The map could not be drawn: ${messageOf(error)}. This is an error in this page, ` +
      `not something you did. Error report ${crash.errorReportId} has been generated; ` +
      'give its id to your support contact.',
  )
}

onMounted(() => {
  void readLocations()
  if (mapContainer.value === null) return
  try {
    const created = new maplibregl.Map({
      container: mapContainer.value,
      style: MAP_STYLE_URL,
      center: [10, 30],
      zoom: 1.5,
      attributionControl: { compact: true },
    })
    created.addControl(new maplibregl.NavigationControl({ showCompass: false }), 'top-right')
    created.on('load', () => {
      mapState.value = 'ready'
    })
    created.on('error', (event: maplibregl.ErrorEvent) => {
      // A tile that fails after the map is drawn leaves a gap, not a broken page; only a
      // failure before the first draw replaces the map with its reason.
      if (mapState.value !== 'loading') return
      if (event.error instanceof maplibregl.AJAXError) {
        // A download that failed: the browser could not reach the map's address.
        failWith(
          `The map could not be loaded: ${event.error.message}. The map is loaded from ` +
            'tiles.openfreemap.org; check that this browser can reach that address, then reload the page.',
        )
        return
      }
      failWithDefect(event.error, 'map load')
    })
    map.value = created
  } catch (error) {
    if (error instanceof maplibregl.GPUInitializationError) {
      // The browser offers no WebGL: switched off, or no GPU driver.
      failWith(
        `The map could not be drawn: ${error.message}. The map needs WebGL; ` +
          "switch on hardware acceleration in the browser's settings, then reload the page.",
      )
      return
    }
    failWithDefect(error, 'map creation')
  }
})

onBeforeUnmount(() => {
  for (const marker of markers) marker.remove()
  markers = []
  map.value?.remove()
  map.value = null
})
</script>

<style>
/* The marker popup in the map's dark palette, its lines kept apart. */
.locations-popup .maplibregl-popup-content {
  background: rgba(12, 12, 12, 0.92);
  color: #e5e5e5;
  border: 1px solid rgba(255, 255, 255, 0.15);
  font-size: 12px;
  white-space: pre-line;
  padding: 6px 10px;
}
.locations-popup .maplibregl-popup-tip {
  display: none;
}
</style>
