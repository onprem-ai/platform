<template>
  <Dialog :open="open" @update:open="onOpenChange">
    <DialogContent class="max-h-[85vh] max-w-3xl overflow-y-auto">
      <DialogHeader>
        <DialogTitle>Select a sample</DialogTitle>
        <DialogDescription>
          Bundled sample files, served locally from {{ PLAYGROUND_SAMPLES_BASE_URL }}/.
        </DialogDescription>
      </DialogHeader>

      <div class="space-y-5">
        <div v-for="group in sampleGroups" :key="group.category" class="space-y-2">
          <h4 class="text-xs font-semibold text-muted-foreground">{{ group.category }}</h4>

          <!-- Image / document samples: thumbnail grid, click to select -->
          <div v-if="group.kind !== 'audio'" class="grid grid-cols-2 gap-3 sm:grid-cols-3">
            <button
              v-for="sample in group.samples"
              :key="sample.fileName"
              type="button"
              class="rounded-md border p-3 text-center transition-colors hover:bg-muted/40"
              :title="sample.description"
              @click="selectSample(sample)"
            >
              <img
                :src="playgroundSampleUrl(sample.thumbFileName ?? sample.fileName)"
                :alt="sample.label"
                class="mb-2 h-20 w-full rounded-sm bg-muted/20 object-contain"
              />
              <div class="text-xs font-medium">{{ sample.label }}</div>
              <div class="text-xs text-muted-foreground">
                {{ sample.description }} ({{ formatSize(sample.sizeBytes) }})
              </div>
            </button>
          </div>

          <!-- Audio samples: inline play/stop + Use button -->
          <div v-else class="grid gap-2 md:grid-cols-2">
            <div
              v-for="sample in group.samples"
              :key="sample.fileName"
              class="flex items-start gap-2 rounded-md border p-2 transition-colors hover:bg-muted/40"
            >
              <Button
                type="button"
                variant="ghost"
                size="icon"
                class="h-8 w-8 shrink-0 rounded-full"
                :title="playingFileName === sample.fileName ? 'Stop' : 'Play'"
                @click="toggleAudioPlayback(sample)"
              >
                <Square
                  v-if="playingFileName === sample.fileName"
                  class="h-3.5 w-3.5 fill-current"
                />
                <Play v-else class="h-3.5 w-3.5" />
              </Button>
              <div class="min-w-0 flex-1">
                <div class="flex items-center justify-between gap-2">
                  <span class="truncate text-xs font-medium">{{ sample.label }}</span>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    class="h-6 px-2 text-xs"
                    @click="selectSample(sample)"
                  >
                    Use
                  </Button>
                </div>
                <div class="mt-0.5 text-xs text-muted-foreground">
                  {{ sample.description }} ({{ formatSize(sample.sizeBytes) }})
                </div>
                <div v-if="sample.source" class="mt-0.5 text-[10px] text-muted-foreground/70">
                  Source: {{ sample.source }}
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * Sample picker dialog for the playground panels (ported from the
 * ai-api-lab template's SamplePickerModal). Lists the bundled sample
 * assets grouped by category, filtered by the `kinds` prop; audio rows
 * get an inline play/stop preview through ONE shared HTMLAudioElement
 * (starting a sample stops the previous one; closing the dialog stops
 * playback). Selecting emits `{url, filename, mimeType}` -- the panels
 * fetch the asset themselves (via fetchUrlAsFile) so their existing
 * size/mime checks and upload paths stay identical to manual file picks.
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { Play, Square } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  PLAYGROUND_SAMPLE_ASSETS,
  PLAYGROUND_SAMPLES_BASE_URL,
  playgroundSampleUrl,
  type PlaygroundSampleAsset,
  type PlaygroundSampleKind,
} from '@/components/playground/playground-sample-assets'
import { formatSize } from '@/utils/formatSize'

const props = defineProps<{
  open: boolean
  /** Which sample kinds this panel accepts (filters the listing). */
  kinds: PlaygroundSampleKind[]
}>()

const emit = defineEmits<{
  'update:open': [open: boolean]
  selected: [selection: { url: string; filename: string; mimeType: string }]
}>()

interface PlaygroundSampleGroup {
  category: string
  kind: PlaygroundSampleKind
  samples: PlaygroundSampleAsset[]
}

/** Groups (in corpus order) holding only the kinds this panel accepts. */
const sampleGroups = computed<PlaygroundSampleGroup[]>(() => {
  const groupsByCategory = new Map<string, PlaygroundSampleGroup>()
  for (const sample of PLAYGROUND_SAMPLE_ASSETS) {
    if (!props.kinds.includes(sample.kind)) continue
    const existingGroup = groupsByCategory.get(sample.category)
    if (existingGroup) {
      existingGroup.samples.push(sample)
    } else {
      groupsByCategory.set(sample.category, {
        category: sample.category,
        kind: sample.kind,
        samples: [sample],
      })
    }
  }
  return [...groupsByCategory.values()]
})

// ONE audio element shared by all rows: starting a sample implicitly stops
// the previous one because we reuse the same element.
const sharedAudioElement = new Audio()
const playingFileName = ref<string | null>(null)
sharedAudioElement.addEventListener('ended', () => {
  playingFileName.value = null
})
sharedAudioElement.addEventListener('error', () => {
  if (playingFileName.value === null) return
  toast.error(`Failed to play sample "${playingFileName.value}"`)
  playingFileName.value = null
})

function stopAudioPlayback(): void {
  sharedAudioElement.pause()
  playingFileName.value = null
}

function toggleAudioPlayback(sample: PlaygroundSampleAsset): void {
  if (playingFileName.value === sample.fileName) {
    stopAudioPlayback()
    return
  }
  sharedAudioElement.src = playgroundSampleUrl(sample.fileName)
  playingFileName.value = sample.fileName
  sharedAudioElement.play().catch((err: unknown) => {
    toast.error(`Failed to play sample "${sample.fileName}"`, {
      description: err instanceof Error ? err.message : String(err),
    })
    playingFileName.value = null
  })
}

function onOpenChange(openNow: boolean): void {
  if (!openNow) stopAudioPlayback()
  emit('update:open', openNow)
}

function selectSample(sample: PlaygroundSampleAsset): void {
  emit('selected', {
    url: playgroundSampleUrl(sample.fileName),
    filename: sample.fileName,
    mimeType: sample.mimeType,
  })
  onOpenChange(false)
}

// Stop playback when the parent closes the dialog programmatically too.
watch(
  () => props.open,
  (openNow) => {
    if (!openNow) stopAudioPlayback()
  },
)
onBeforeUnmount(stopAudioPlayback)
</script>
