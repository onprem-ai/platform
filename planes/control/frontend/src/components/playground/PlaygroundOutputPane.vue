<template>
  <div class="space-y-2">
    <!-- Inline error: the backend/upstream detail verbatim, never a silent dead pane -->
    <PlaygroundErrorMessage v-if="errorMessage" :message="errorMessage" />

    <Tabs v-model="activeTab" class="w-full">
      <div class="flex items-center justify-between gap-2">
        <TabsList class="grid w-full max-w-xs grid-cols-3">
          <TabsTrigger value="text">Text</TabsTrigger>
          <TabsTrigger value="preview">Preview</TabsTrigger>
          <TabsTrigger value="code">Code</TabsTrigger>
        </TabsList>
        <span v-if="isBusy" class="animate-pulse whitespace-nowrap text-xs text-muted-foreground">
          {{ busyLabel }}
        </span>
      </div>

      <!-- Plain text, streaming target, auto-scroll -->
      <TabsContent value="text" class="mt-2">
        <!-- The reasoning channel, live: reasoning models spend most of their wall
             time here, and an operator who cannot see it cannot tell streaming
             from buffering. Dimmed, bounded, and streaming token by token. -->
        <div
          v-if="reasoningContent"
          class="mb-2 rounded-md border border-dashed bg-muted/30 p-3"
        >
          <div class="mb-1 text-[10px] font-medium uppercase tracking-wide text-muted-foreground">
            Thinking
          </div>
          <pre
            ref="reasoningArea"
            class="max-h-40 overflow-y-auto whitespace-pre-wrap break-words font-mono text-xs text-muted-foreground"
          >{{ reasoningContent }}</pre>
        </div>
        <textarea
          ref="textOutputArea"
          aria-label="Output"
          :value="textContent"
          readonly
          :placeholder="emptyPlaceholder ?? 'Output appears here...'"
          :class="paneSizeClass"
          class="w-full resize-none rounded-md border border-input bg-background p-3 font-mono text-xs placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
        />
      </TabsContent>

      <!-- Rendered markdown -->
      <TabsContent value="preview" class="mt-2">
        <div :class="paneSizeClass" class="overflow-y-auto rounded-md border p-3 text-sm">
          <div
            v-if="textContent"
            class="playground-markdown prose prose-sm dark:prose-invert max-w-none break-words"
            v-html="renderedHtml"
          />
          <p v-else class="text-muted-foreground">
            {{ emptyPlaceholder ?? 'Rendered output appears here...' }}
          </p>
        </div>
      </TabsContent>

      <!-- Read-only code view (raw JSON for passthrough API responses) -->
      <TabsContent value="code" class="mt-2">
        <div :class="paneSizeClass" class="overflow-y-auto">
          <CodeBlock :value="codeContent ?? textContent" />
        </div>
      </TabsContent>
    </Tabs>
  </div>
</template>

<script setup lang="ts">
/**
 * Shared 3-tab output pane (Text / Preview / Code) used by all playground
 * panels -- the tab pattern is ported from ai-api-lab LlmOcr.tsx. All tabs
 * bind to the same reactive props, so streaming updates land in whichever
 * tab is active.
 */
import { computed, nextTick, ref, watch } from 'vue'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import CodeBlock from '@/components/CodeBlock.vue'
import PlaygroundErrorMessage from '@/components/playground/PlaygroundErrorMessage.vue'
import { useMarkdown } from '@/composables/useMarkdown'

export type PlaygroundOutputTab = 'text' | 'preview' | 'code'

const props = defineProps<{
  /** Text-tab content; the Preview tab renders it as markdown. */
  textContent: string
  /** The reasoning channel, shown dimmed above the answer while it streams. */
  reasoningContent?: string
  /** Code-tab content override (e.g. the full JSON while Text shows the transcript). */
  codeContent?: string
  isBusy: boolean
  /** JSON responses (passthrough APIs) default to 'code'; LLM/transcript text to 'text'. */
  defaultTab?: PlaygroundOutputTab
  errorMessage: string | null
  emptyPlaceholder?: string
}>()

const activeTab = ref<PlaygroundOutputTab>(props.defaultTab ?? 'text')
const textOutputArea = ref<HTMLTextAreaElement | null>(null)
const reasoningArea = ref<HTMLElement | null>(null)

const paneSizeClass = 'h-[45vh] min-h-[240px]'

/** The busy label says which channel the model is in: the reasoning phase is
 *  visible progress, not a stalled request. */
const busyLabel = computed(() =>
  props.reasoningContent && !props.textContent ? 'Thinking...' : 'Running...',
)

// Preview markdown (sequence-guarded in useMarkdown: a slow render never
// overwrites a newer one during streaming).
const { html: renderedHtml, update: updateRenderedMarkdown } = useMarkdown()
watch(() => props.textContent, (content) => void updateRenderedMarkdown(content), {
  immediate: true,
})

// Auto-scroll the text tab while streaming, and when switching back to it
// (the TabsContent remounts, so the scroll position starts at the top).
function scrollTextToBottom(): void {
  nextTick(() => {
    const area = textOutputArea.value
    if (area) area.scrollTop = area.scrollHeight
    // The thinking block streams too; keep its newest line in view.
    const reasoning = reasoningArea.value
    if (reasoning) reasoning.scrollTop = reasoning.scrollHeight
  })
}
watch(() => props.textContent, scrollTextToBottom)
watch(() => props.reasoningContent, scrollTextToBottom)
watch(activeTab, (tab) => {
  if (tab === 'text') scrollTextToBottom()
})
</script>

<style>
.playground-markdown pre {
  border-radius: 0.5rem;
  padding: 1rem;
  overflow-x: auto;
  margin: 0.5rem 0;
}

.playground-markdown code {
  font-size: 0.8rem;
  line-height: 1.5;
}

.playground-markdown :not(pre) > code {
  background-color: rgba(110, 118, 129, 0.2);
  padding: 0.15rem 0.35rem;
  border-radius: 0.25rem;
  font-size: 0.85em;
}

.playground-markdown p {
  margin: 0.4rem 0;
}

.playground-markdown ul,
.playground-markdown ol {
  margin: 0.4rem 0;
  padding-left: 1.5rem;
}

.playground-markdown h1,
.playground-markdown h2,
.playground-markdown h3 {
  margin: 0.6rem 0 0.3rem;
}
</style>
