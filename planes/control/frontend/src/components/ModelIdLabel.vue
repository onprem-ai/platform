<template>
  <div class="flex items-center gap-2">
    <span class="truncate">
      <span class="text-muted-foreground">{{ org }}</span><span class="text-muted-foreground mx-1">/</span><span class="font-bold">{{ name }}</span>
    </span>
    <button
      class="text-muted-foreground hover:text-foreground transition-colors flex-shrink-0"
      @click.stop="handleCopy"
      title="Copy model ID"
    >
      <Copy class="h-3.5 w-3.5" :stroke-width="1.5" />
    </button>
    <a
      :href="huggingFaceUrl"
      target="_blank"
      rel="noopener noreferrer"
      class="text-muted-foreground hover:text-foreground transition-colors flex-shrink-0"
      title="Open on Hugging Face"
      @click.stop
    >
      <ExternalLink class="h-3.5 w-3.5" :stroke-width="1.5" />
    </a>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Copy, ExternalLink } from 'lucide-vue-next'
import { copyToClipboard } from '@/utils/clipboard'

const props = defineProps<{
  modelId: string
}>()

const org = computed(() => props.modelId.split('/')[0])
const name = computed(() => props.modelId.split('/').slice(1).join('/'))
const huggingFaceUrl = computed(() => `https://huggingface.co/${props.modelId}`)

const handleCopy = (): void => {
  void copyToClipboard(props.modelId)
}
</script>
