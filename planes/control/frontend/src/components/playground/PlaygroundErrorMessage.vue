<template>
  <div
    class="rounded-lg border border-destructive/50 bg-destructive/10 px-4 py-3 text-sm text-destructive"
    role="alert"
  >
    <div class="mb-2 font-medium">Request failed</div>
    <div class="space-y-3 text-xs">
      <template v-for="(piece, pieceIndex) in pieces" :key="pieceIndex">
        <p v-if="isUrl(piece)">
          <a
            :href="piece"
            target="_blank"
            rel="noopener noreferrer"
            class="break-all font-mono font-medium underline underline-offset-2"
          >{{ piece }}</a>
        </p>
        <p v-else class="whitespace-pre-wrap break-words">{{ piece }}</p>
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * A playground request's error, as the operator reads it: the message's pieces
 * (separated by a blank line) one below the other, and a piece that is only an
 * http(s) URL as a link that opens in a new tab. A verbatim error from the API
 * gateway or the engine has no blank line and shows as one piece.
 */
import { computed } from 'vue'

const props = defineProps<{
  message: string
}>()

const pieces = computed(() =>
  props.message
    .split(/\n\s*\n/)
    .map((piece) => piece.trim())
    .filter((piece) => piece !== ''),
)

function isUrl(piece: string): boolean {
  return /^https?:\/\/\S+$/.test(piece)
}
</script>
