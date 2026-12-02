<template>
  <Dialog :open="isOpen" @update:open="(value: boolean) => { if (!value) close() }">
    <DialogContent class="max-w-4xl">
      <Button
        variant="ghost"
        size="icon"
        class="absolute right-4 top-4 h-7 w-7 rounded-sm opacity-70 hover:opacity-100"
        @click="close()"
      >
        <X class="h-4 w-4" />
        <span class="sr-only">Close</span>
      </Button>
      <DialogHeader>
        <DialogTitle>{{ title }}</DialogTitle>
        <DialogDescription v-if="description !== null">{{ description }}</DialogDescription>
      </DialogHeader>
      <!-- Contain, never crop: a preview that cut the image would defeat itself.
           Sources may be URLs or data URIs; the caller decides what to show. -->
      <div class="flex items-center justify-center rounded-md border bg-muted/20 p-2">
        <img :src="source" :alt="title" class="max-h-[70vh] max-w-full object-contain" />
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * One reusable enlarged image preview, opened by name from whatever shows a
 * thumbnail. No fetching, no state beyond the open image: the caller hands a
 * source (URL or data URI) and a title, this dialog only displays it -- fitted
 * to the viewport, never cropped.
 */

import { ref } from 'vue'
import { X } from 'lucide-vue-next'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'

const isOpen = ref(false)
const source = ref('')
const title = ref('')
const description = ref<string | null>(null)

function openDialog(imageSource: string, imageTitle: string, imageDescription?: string): void {
  source.value = imageSource
  title.value = imageTitle
  description.value = imageDescription ?? null
  isOpen.value = true
}

function close(): void {
  isOpen.value = false
}

defineExpose({ openDialog })
</script>
