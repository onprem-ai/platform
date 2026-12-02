<template>
  <Dialog :open="!!error" @update:open="(open: boolean) => { if (!open) emit('close') }">
    <DialogContent class="max-w-lg">
      <DialogHeader>
        <DialogTitle class="flex items-center gap-2 text-destructive">
          <AlertCircle class="h-5 w-5" />
          {{ title }}
        </DialogTitle>
        <DialogDescription class="text-sm text-foreground whitespace-pre-wrap mt-2">
          {{ error }}
        </DialogDescription>
      </DialogHeader>
      <div class="flex justify-end gap-2">
        <Button variant="outline" size="sm" @click="emit('close')">Close</Button>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription } from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { AlertCircle } from 'lucide-vue-next'

withDefaults(defineProps<{
  error: string | null
  title?: string
}>(), {
  title: 'Error',
})

const emit = defineEmits<{
  close: []
}>()
</script>
