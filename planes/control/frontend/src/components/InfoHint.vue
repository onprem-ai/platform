<script setup lang="ts">
// The one icon that keeps a long explanation out of a row ("compact inline, depth in
// a dialog", DEVELOPMENT.md UI). The row shows the fact; this icon carries the why.
//
// - `tone` says what the text is: `info` (an explanation, the default) draws a muted
//   info icon; `alert` (something to look at: a failure, a warning) draws an alert
//   triangle in the normal text colour.
// - `title` opens the text in a dialog with that heading: for a long reason (a failure
//   message, the next step), or one worth selecting and copying. Without a title the
//   text opens in a small popover beside the icon, for a sentence or two.
// - The default slot replaces the dialog's body when the explanation has structure
//   (labelled facts, several items); `text` then stays the short summary screen
//   readers announce on the icon.
// - `label` names the icon for screen readers by what it explains ("About Works
//   from"), for an explanation too long to be a name itself: the help of a form field,
//   several lines. Without it the text itself is the name, so a short reason is
//   announced without opening.
// Both open at once on a click (or Enter), never after the browser's delay for a
// native title. The popover keeps the text's line breaks, as the dialog does.
import { computed } from 'vue'
import { Info, TriangleAlert } from 'lucide-vue-next'

import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from '@/components/ui/dialog'

export type InfoHintTone = 'info' | 'alert'

defineOptions({ inheritAttrs: false })

const props = withDefaults(defineProps<{
  text: string
  tone?: InfoHintTone
  /** The dialog's heading; without one the text opens in a popover. */
  title?: string
  /** The icon's accessible name, in place of the text itself. */
  label?: string
}>(), {
  tone: 'info',
  title: undefined,
  label: undefined,
})

const TONES = {
  info: { icon: Info, class: 'text-muted-foreground hover:text-foreground' },
  alert: { icon: TriangleAlert, class: 'text-foreground hover:text-foreground/70' },
} as const

const tone = computed(() => TONES[props.tone])
</script>

<template>
  <Dialog v-if="title !== undefined">
    <DialogTrigger as-child>
      <button
        type="button"
        class="inline-flex shrink-0 cursor-pointer"
        :class="tone.class"
        :aria-label="label ?? text"
        :data-tone="props.tone"
        v-bind="$attrs"
      >
        <component :is="tone.icon" class="h-4 w-4" />
      </button>
    </DialogTrigger>
    <DialogContent class="max-w-xl">
      <DialogHeader>
        <DialogTitle class="flex items-center gap-2 leading-snug">
          <component :is="tone.icon" class="h-5 w-5 shrink-0" :class="tone.class" />
          {{ title }}
        </DialogTitle>
        <DialogDescription :class="$slots.default ? 'sr-only' : 'mt-2 select-text whitespace-pre-wrap break-words text-sm text-foreground'">
          {{ text }}
        </DialogDescription>
      </DialogHeader>
      <div v-if="$slots.default" class="select-text text-sm">
        <slot />
      </div>
    </DialogContent>
  </Dialog>

  <Popover v-else>
    <PopoverTrigger as-child>
      <button
        type="button"
        class="inline-flex shrink-0 cursor-help"
        :class="tone.class"
        :aria-label="label ?? text"
        :data-tone="props.tone"
        v-bind="$attrs"
      >
        <component :is="tone.icon" class="h-4 w-4" />
      </button>
    </PopoverTrigger>
    <PopoverContent class="w-80 select-text whitespace-pre-line p-3 text-xs" side="top">
      {{ text }}
    </PopoverContent>
  </Popover>
</template>
