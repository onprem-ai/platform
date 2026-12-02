<template>
  <div class="space-y-1 text-xs text-muted-foreground" data-testid="smoke-test-form-parts">
    <p class="font-medium">Smoke test form (from the deploy profile)</p>
    <p
      v-if="parts === null"
      title="The deploy profile's smoke test sends a JSON body, not a multipart form"
    >
      N/A
    </p>
    <ul v-else class="space-y-0.5 font-mono">
      <li v-for="(part, index) in parts" :key="`${index}-${part.name}`" :title="part.file ?? undefined">
        <template v-if="part.file !== null">
          {{ part.name }} = @{{ part.filename }} ({{ part.content_type }}<template
            v-if="part.size_bytes !== null"
          >, {{ formatSize(part.size_bytes) }}</template>)
        </template>
        <template v-else>{{ part.name }} = {{ part.value }}</template>
      </li>
    </ul>
  </div>
</template>

<script setup lang="ts">
/**
 * The multipart/form-data form a deploy profile's smoke test sends, part by part, as
 * the control plane renders it: read-only. A file part names the profile file, its
 * media type and its size; its bytes stay in the control plane and never reach the
 * browser. A smoke test that sends a JSON body has no form: the absence marker says so.
 */
import type { PlaygroundSmokeTestMultipartPart } from '@/composables/usePlaygroundModels'
import { formatSize } from '@/utils/formatSize'

defineProps<{
  parts: PlaygroundSmokeTestMultipartPart[] | null
}>()
</script>
