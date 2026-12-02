<template>
  <Dialog :open="open" @update:open="onOpenChange">
    <DialogContent class="max-h-[85vh] max-w-3xl overflow-y-auto">
      <DialogHeader>
        <DialogTitle>{{ title ?? 'Example prompts' }}</DialogTitle>
        <DialogDescription>
          {{ description ?? 'Curated prompts grouped by theme. Pick one to fill the prompt field.' }}
        </DialogDescription>
      </DialogHeader>

      <div class="space-y-5">
        <div v-for="group in promptGroups" :key="group.theme" class="space-y-2">
          <h4 class="text-xs font-semibold text-muted-foreground">{{ group.theme }}</h4>
          <div class="grid gap-2 sm:grid-cols-2">
            <button
              v-for="example in group.prompts"
              :key="example.prompt"
              type="button"
              class="rounded-md border p-3 text-left transition-colors hover:bg-muted/40"
              @click="selectPrompt(example.prompt)"
            >
              <div class="line-clamp-3 text-xs leading-relaxed">{{ example.prompt }}</div>
              <div class="mt-1.5 text-xs text-muted-foreground">{{ example.description }}</div>
            </button>
          </div>
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * Shared example-prompt picker for generation playground panels. The image
 * panel uses its existing ai-api-lab corpus by default; specialized panels can
 * provide their own typed corpus. Selecting a card fills the panel's prompt
 * textarea and closes the dialog.
 */
import { computed } from 'vue'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { PLAYGROUND_IMAGE_PROMPTS } from '@/components/playground/playground-image-prompts'
import type { PlaygroundPromptExample } from '@/components/playground/playground-prompt-examples'

const props = defineProps<{
  open: boolean
  prompts?: PlaygroundPromptExample[]
  title?: string
  description?: string
}>()

const emit = defineEmits<{
  'update:open': [open: boolean]
  selected: [prompt: string]
}>()

interface PlaygroundPromptGroup {
  theme: string
  prompts: PlaygroundPromptExample[]
}

/** Groups (in corpus order) -- same grouping approach as PlaygroundSamplePicker. */
const promptGroups = computed<PlaygroundPromptGroup[]>(() => {
  const groupsByTheme = new Map<string, PlaygroundPromptGroup>()
  for (const example of props.prompts ?? PLAYGROUND_IMAGE_PROMPTS) {
    const existingGroup = groupsByTheme.get(example.theme)
    if (existingGroup) {
      existingGroup.prompts.push(example)
    } else {
      groupsByTheme.set(example.theme, { theme: example.theme, prompts: [example] })
    }
  }
  return [...groupsByTheme.values()]
})

function onOpenChange(openNow: boolean): void {
  emit('update:open', openNow)
}

function selectPrompt(prompt: string): void {
  emit('selected', prompt)
  onOpenChange(false)
}
</script>
