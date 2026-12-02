<template>
  <div
    class="rounded-md border border-border/50 bg-muted/30 px-3 py-2 text-xs"
    data-testid="agent-thinking"
  >
    <!-- The header switches between collapsed and the three-line preview. -->
    <button
      type="button"
      class="flex w-full cursor-pointer select-none items-center gap-2 text-left text-muted-foreground"
      :aria-expanded="view !== 'collapsed'"
      @click="choose(view === 'collapsed' ? 'preview' : 'collapsed')"
    >
      <Loader2 v-if="active" class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
      <span data-testid="agent-thinking-title">{{ title }}</span>
      <ChevronDown
        class="ml-auto h-3 w-3 transition-transform"
        :class="{ 'rotate-180': view !== 'collapsed' }"
        aria-hidden="true"
      />
    </button>
    <template v-if="view !== 'collapsed'">
      <!-- Preview: at most three lines as drawn (a long line wraps), always showing the
           latest; the box keeps its height while lines stream in. Full: all of it. -->
      <div
        ref="textBox"
        class="mt-1.5 whitespace-pre-wrap break-words font-sans leading-4 text-muted-foreground"
        :class="view === 'preview' ? 'max-h-12 overflow-hidden' : ''"
        data-testid="agent-thinking-text"
      >{{ content }}</div>
      <button
        type="button"
        class="mt-1 text-muted-foreground underline underline-offset-2"
        data-testid="agent-thinking-toggle-full"
        @click="choose(view === 'full' ? 'preview' : 'full')"
      >{{ view === 'full' ? 'Show less' : 'Show all' }}</button>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { ChevronDown, Loader2 } from 'lucide-vue-next'

const props = defineProps<{
  content: string
  /** True while the model is still thinking. */
  active: boolean
  /** When the thinking began and, once it ended, when it ended (ISO 8601). */
  startedAt: string
  endedAt?: string
}>()

/** collapsed: the title only; preview: the latest three lines as drawn; full: all of it.
 * While the model thinks the box shows the preview; when the thinking ends it collapses,
 * unless the reader chose a view themselves. */
type View = 'collapsed' | 'preview' | 'full'

const view = ref<View>(props.active ? 'preview' : 'collapsed')
let chosenByReader = false
const textBox = ref<HTMLElement | null>(null)

function choose(next: View) {
  chosenByReader = true
  view.value = next
}

watch(
  () => props.active,
  (active) => {
    if (!active && !chosenByReader) view.value = 'collapsed'
  },
)

// The preview always shows the end: keep its clipped text scrolled to the bottom.
watch(
  [() => props.content, view],
  () => {
    if (view.value !== 'preview') return
    void nextTick(() => {
      if (textBox.value) textBox.value.scrollTop = textBox.value.scrollHeight
    })
  },
  { immediate: true },
)

const now = ref(Date.now())
let ticker: ReturnType<typeof setInterval> | null = null

watch(
  () => props.active,
  (active) => {
    if (ticker !== null) clearInterval(ticker)
    ticker = active ? setInterval(() => (now.value = Date.now()), 1000) : null
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  if (ticker !== null) clearInterval(ticker)
})

const milliseconds = computed(() => {
  const started = Date.parse(props.startedAt)
  const ended = props.endedAt ? Date.parse(props.endedAt) : now.value
  return Math.max(0, ended - started)
})

/** "420 ms" below a second, else whole seconds: most thinking between two tool calls is
 * shorter than a second, and "0 s" says nothing. */
function duration(ms: number): string {
  return ms < 1000 ? `${Math.round(ms)} ms` : `${Math.round(ms / 1000)} s`
}

// While thinking the clock ticks once a second, so it shows whole seconds only.
const title = computed(() => {
  if (!props.active) return `Thought for ${duration(milliseconds.value)}`
  return milliseconds.value < 1000 ? 'Thinking' : `Thinking ${Math.floor(milliseconds.value / 1000)} s`
})
</script>
