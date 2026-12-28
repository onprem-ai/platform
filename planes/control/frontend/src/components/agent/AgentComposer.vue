<template>
  <form @submit.prevent="handleSubmit" class="flex gap-2">
    <textarea
      ref="inputRef"
      v-model="message"
      aria-label="Message to the agent"
      :disabled="streaming"
      placeholder="Ask the agent, or type /compact to summarize the earlier messages"
      rows="1"
      class="flex-1 min-h-[40px] max-h-[120px] resize-none rounded-md border border-input bg-background px-3 py-2 text-sm ring-offset-background placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50"
      @keydown.enter.exact.prevent="handleSubmit"
      @input="autoResize"
    />
    <!-- While a stream/tool runs the send button becomes a stop button that
         cancels the run, instead of a dead disabled button. type="button"
         so clicking it never triggers the form's submit handler. -->
    <Button
      v-if="streaming"
      type="button"
      size="icon"
      variant="outline"
      class="shrink-0"
      title="Stop the running response"
      @click="emit('stop')"
    >
      <Square class="h-4 w-4 fill-current" />
    </Button>
    <Button
      v-else
      type="submit"
      size="icon"
      :disabled="!message.trim() || !!disabledReason"
      :title="disabledReason ?? 'Send'"
      class="shrink-0"
    >
      <Send class="h-4 w-4" />
    </Button>
  </form>
</template>

<script setup lang="ts">
import { ref, nextTick, watch, onMounted } from 'vue'
import { Button } from '@/components/ui/button'
import { Send, Square } from 'lucide-vue-next'

const props = defineProps<{
  streaming?: boolean
  /** Why a message cannot be sent now; the send button is disabled and says it. */
  disabledReason?: string | null
}>()

const emit = defineEmits<{
  send: [message: string]
  stop: []
}>()

const message = ref('')
const inputRef = ref<HTMLTextAreaElement | null>(null)

function handleSubmit() {
  const trimmed = message.value.trim()
  if (!trimmed || props.streaming || props.disabledReason) return
  emit('send', trimmed)
  message.value = ''
  nextTick(() => {
    if (inputRef.value) {
      inputRef.value.style.height = 'auto'
    }
  })
}

function autoResize() {
  const el = inputRef.value
  if (!el) return
  el.style.height = 'auto'
  el.style.height = Math.min(el.scrollHeight, 120) + 'px'
}

function focus() {
  nextTick(() => inputRef.value?.focus())
}

onMounted(focus)

defineExpose({ focus })

// Re-focus when the input becomes enabled again (e.g. after streaming ends)
watch(() => props.streaming, (isStreaming, wasStreaming) => {
  if (wasStreaming && !isStreaming) {
    nextTick(() => inputRef.value?.focus())
  }
})
</script>
