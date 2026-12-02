<template>
  <div class="flex flex-col gap-2 min-w-0">
    <h2 class="text-sm font-semibold text-muted-foreground px-1">Deployed Models</h2>

    <!-- Fetch failure: always visible, never an empty rail pretending zero models -->
    <div
      v-if="error"
      class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    >
      {{ error }}
    </div>

    <div v-else-if="loading && models.length === 0" class="p-3 text-sm text-muted-foreground">
      Loading models...
    </div>

    <!-- No models deployed: explicit empty state linking to the catalog -->
    <div
      v-else-if="models.length === 0"
      class="rounded-md border border-dashed p-4 text-sm text-muted-foreground space-y-2"
    >
      <p>No models are deployed.</p>
      <RouterLink
        :to="{ name: RouteNames.Models }"
        class="inline-flex items-center gap-1 text-foreground hover:underline"
      >
        <Box class="h-4 w-4" />
        Deploy one from the catalog
      </RouterLink>
    </div>

    <button
      v-for="model in models"
      :key="model.aiModelId"
      type="button"
      class="w-full rounded-md border p-3 text-left transition-colors"
      :class="railItemClass(model)"
      :disabled="model.playgroundType === 'unsupported'"
      :title="model.playgroundType !== 'unsupported' ? `Open playground for ${model.aiModelId}` : NO_PLAYGROUND_HINT"
      @click="$emit('select', model.aiModelId)"
    >
      <div class="flex items-center gap-3 min-w-0">
        <ModelLogoTile :logo-url="model.logoUrl" :alt="model.aiModelId" size="md" />
        <div class="min-w-0 flex-1 space-y-0.5">
          <div class="flex items-center gap-1.5">
            <!-- Availability dot: the control plane's availability the /apis page
                 shows, in the same colours, and the hover says why, in the
                 control plane's words. -->
            <span
              class="h-2 w-2 rounded-full flex-shrink-0"
              :class="servingDotClass(model)"
              :title="servingTitle(model)"
            />
            <code class="truncate font-mono text-xs">{{ model.aiModelId }}</code>
          </div>
          <div v-if="model.displayName" class="truncate text-xs text-muted-foreground">
            {{ model.displayName }}
          </div>
          <div class="flex flex-wrap gap-1 pt-0.5">
            <span v-for="hint in capabilityHints(model)" :key="hint" :class="hintBadgeClass">
              {{ hint }}
            </span>
          </div>
          <div
            v-if="model.playgroundType === 'unsupported'"
            class="pt-0.5 text-xs text-muted-foreground italic"
          >
            {{ NO_PLAYGROUND_HINT }}
          </div>
        </div>
      </div>
    </button>
  </div>
</template>

<script setup lang="ts">
import { RouterLink } from 'vue-router'
import { Box } from 'lucide-vue-next'
import ModelLogoTile from '@/components/ModelLogoTile.vue'
import { RouteNames } from '@/router/route-names'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import { describeAvailability } from '@/utils/deployStages'

const props = defineProps<{
  models: PlaygroundModel[]
  selectedModelId: string | null
  loading: boolean
  error: string | null
}>()

defineEmits<{
  select: [aiModelId: string]
}>()

const NO_PLAYGROUND_HINT = 'No playground for this model type yet'
const hintBadgeClass =
  'inline-block rounded bg-muted px-1.5 py-0.5 text-[10px] font-medium text-muted-foreground'

function railItemClass(model: PlaygroundModel): string {
  if (model.playgroundType === 'unsupported') return 'cursor-not-allowed opacity-60'
  if (model.aiModelId === props.selectedModelId) return 'border-primary bg-accent/50'
  return 'cursor-pointer hover:bg-accent hover:text-accent-foreground'
}

function servingDotClass(model: PlaygroundModel): string {
  return describeAvailability(model.availability).dotClass
}

function servingTitle(model: PlaygroundModel): string {
  const label = describeAvailability(model.availability).label
  if (model.availability === 'SERVING') {
    return `${label} -- a client sending this name gets an answer`
  }
  return model.availabilityReason === null ? label : `${label}: ${model.availabilityReason}`
}

function capabilityHints(model: PlaygroundModel): string[] {
  const hints: string[] = []
  // Non-chat playground types get an explicit badge so the operator knows
  // which panel opens before clicking.
  if (model.playgroundType === 'passthrough-json') hints.push('custom api')
  if (model.playgroundType === 'transcription') hints.push('transcription')
  if (model.playgroundType === 'image-gen') hints.push('image gen')
  if (model.playgroundType === 'embeddings') hints.push('embeddings')
  if (model.visionCapable) hints.push('vision')
  if (model.toolUse) hints.push('tools')
  if (model.reasoning) hints.push('reasoning')
  if (model.contextLength) hints.push(`${Math.round(model.contextLength / 1024)}k ctx`)
  return hints
}
</script>
