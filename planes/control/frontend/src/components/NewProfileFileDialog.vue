<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="sm:max-w-md">
      <DialogHeader>
        <DialogTitle>New file in {{ profileName }}</DialogTitle>
        <DialogDescription>
          The file is added empty, as one commit; edit it once it opens.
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
        <p v-if="refusal !== null" class="text-xs text-destructive" data-testid="new-file-refusal">{{ refusal }}</p>
        <DialogFooter>
          <Button type="button" variant="outline" @click="emit('update:open', false)">Cancel</Button>
          <Button type="submit" :disabled="path.trim() === '' || refusal !== null" data-testid="new-file-create">Create</Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/** Ask for a new file's path inside a deploy profile; the page commits it. */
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
  create: [path: string]
}>()

const path = ref('')
watch(
  () => props.open,
  (open) => {
    if (open) path.value = ''
  },
)

/** The one check a typist needs at once; the control plane checks the rest. */
const refusal = computed(() =>
  props.existingPaths.includes(path.value.trim().replace(/^\/+/, ''))
    ? 'The profile already holds this file; open it from the tree instead.'
    : null,
)

function submit(): void {
  const trimmed = path.value.trim().replace(/^\/+/, '')
  if (trimmed !== '' && refusal.value === null) emit('create', trimmed)
}
</script>
