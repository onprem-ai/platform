<!-- src/components/BetaFeaturesCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <FlaskConical class="h-5 w-5" />
        Beta features
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        Features that are still being built. Each one has its own switch and is off until an
        administrator switches it on. A switched-off feature's page and API are unavailable for
        everyone.
      </p>
    </CardHeader>
    <CardContent>
      <div v-if="features === null && failure === null" class="flex justify-center py-4">
        <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="beta-features-loading" />
      </div>
      <ApiFailureMessage
        v-else-if="failure !== null && features === null"
        :failure="failure"
        data-testid="beta-features-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <ul v-else class="divide-y" data-testid="beta-features-list">
        <li
          v-for="feature in features ?? []"
          :key="feature.name"
          class="flex items-start justify-between gap-4 py-3"
          :data-testid="`beta-feature-${feature.name}`"
        >
          <div class="space-y-1">
            <Label :for="`beta-feature-switch-${feature.name}`" class="font-medium">
              {{ feature.title }}
            </Label>
            <p class="text-sm text-muted-foreground">{{ feature.description }}</p>
          </div>
          <div class="flex items-center gap-2">
            <Loader2 v-if="switching === feature.name" class="h-4 w-4 animate-spin text-muted-foreground" />
            <Switch
              :id="`beta-feature-switch-${feature.name}`"
              :model-value="feature.enabled"
              :disabled="!canSwitch || switching !== null"
              :data-testid="`beta-feature-switch-${feature.name}`"
              @update:model-value="(enabled: boolean) => switchFeature(feature.name, enabled)"
            />
            <InfoHint
              v-if="!canSwitch"
              :data-testid="`beta-feature-why-${feature.name}`"
              text="Switching a beta feature needs the permission settings:write, which your account does not hold. An administrator gives an account a role under Configuration → Access → Users."
            />
          </div>
        </li>
      </ul>
      <ApiFailureMessage
        v-if="failure !== null && features !== null"
        :failure="failure"
        data-testid="beta-features-switch-error"
        class="mt-3 select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's Beta features: one switch per beta feature, each switched on
 * and off on its own (PUT /api/config/beta-features names one feature). Which features
 * exist, their names and descriptions are the control plane's (control_plane/
 * feature_flags.py); this card only lists what it answered.
 *
 * After a switch the page reads the control plane's features again, so the menu and the
 * pages follow at once.
 */
import { computed, onMounted, ref } from 'vue'
import axios from 'axios'
import { FlaskConical, Loader2 } from 'lucide-vue-next'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { useAuthStore } from '@/stores/auth'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import { apiFailureOf, type ApiFailure } from '@/utils/error'

/** Mirrors the control plane's `BetaFeatureView`. */
interface BetaFeature {
  name: string
  title: string
  description: string
  enabled: boolean
}

interface BetaFeaturesView {
  beta_features: BetaFeature[]
}

const BETA_FEATURES_PATH = '/api/config/beta-features'

const authStore = useAuthStore()
const { reload: reloadControlPlaneFacts } = useControlPlaneFacts()

/** Null until the control plane answered. */
const features = ref<BetaFeature[] | null>(null)
const failure = ref<ApiFailure | null>(null)
/** The feature whose switch is being saved. */
const switching = ref<string | null>(null)

const canSwitch = computed(() => authStore.can('settings:write'))

async function load(): Promise<void> {
  try {
    const { data } = await axios.get<BetaFeaturesView>(BETA_FEATURES_PATH)
    features.value = data.beta_features
    failure.value = null
  } catch (error) {
    failure.value = apiFailureOf(error, 'The beta features could not be read')
  }
}

async function switchFeature(name: string, enabled: boolean): Promise<void> {
  switching.value = name
  try {
    const { data } = await axios.put<BetaFeaturesView>(BETA_FEATURES_PATH, { name, enabled })
    features.value = data.beta_features
    failure.value = null
    await reloadControlPlaneFacts()
  } catch (error) {
    failure.value = apiFailureOf(error, 'The beta feature could not be switched')
  } finally {
    switching.value = null
  }
}

onMounted(load)
</script>
