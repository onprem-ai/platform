<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="sm:max-w-md">
      <DialogHeader>
        <DialogTitle>New file in {{ profileName }}</DialogTitle>
        <DialogDescription>
          The file is added as one commit: empty, to edit once it opens, or with the content
          of a file from this computer.
        </DialogDescription>
      </DialogHeader>
      <form class="flex flex-col gap-4" @submit.prevent="submit">
        <FormField
          v-slot="{ inputId }"
          label="Path"
          hint="Relative to the deploy profile's directory, with '/' between directories, such as journal/2026-11-08.md. Directories are made as needed."
        >
          <Input :id="inputId" v-model="path" placeholder="journal/notes.md" data-testid="new-file-path" />
        </FormField>
        <FormField
          v-slot="{ inputId }"
          label="Upload (optional)"
          hint="A file from this computer, such as a logo or a sample audio file, at most 1 MiB. Without one, the new file is empty."
        >
          <Input :id="inputId" type="file" data-testid="new-file-upload" @change="choose" />
        </FormField>
        <p v-if="refusal !== null" class="text-xs text-destructive" data-testid="new-file-refusal">{{ refusal }}</p>
        <DialogFooter>
          <Button type="button" variant="outline" @click="emit('update:open', false)">Cancel</Button>
          <Button type="submit" :disabled="path.trim() === '' || refusal !== null" data-testid="new-file-create">{{ upload === null ? 'Create' : 'Upload' }}</Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/** Ask for a new file's path inside a deploy profile, and optionally the file to upload
 * there; the page commits it. */
import { computed, ref, watch } from 'vue'

import FormField from '@/components/FormField.vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'

const props = defineProps<{
  open: boolean
  profileName: string
  /** The profile's file paths, relative to its directory. */
  existingPaths: string[]
}>()
const emit = defineEmits<{
  'update:open': [open: boolean]
  create: [path: string, upload: File | null]
}>()

const path = ref('')
const upload = ref<File | null>(null)
watch(
  () => props.open,
  (open) => {
    if (open) {
      path.value = ''
      upload.value = null
    }
  },
)

/** The chosen file names the path when none was typed. */
function choose(event: Event): void {
  upload.value = (event.target as HTMLInputElement).files?.[0] ?? null
  if (upload.value !== null && path.value.trim() === '') path.value = upload.value.name
}

/** The one check a typist needs at once; the control plane checks the rest. */
const refusal = computed(() =>
  props.existingPaths.includes(path.value.trim().replace(/^\/+/, ''))
    ? 'The profile already holds this file; open it from the tree instead.'
    : null,
)

function submit(): void {
  const trimmed = path.value.trim().replace(/^\/+/, '')
  if (trimmed !== '' && refusal.value === null) emit('create', trimmed, upload.value)
}
</script>
