<template>
  <span :title="tooltip" data-testid="control-plane-version">{{ label }}<span
    v-if="developmentCheckout"
    class="ml-1 rounded bg-amber-500/15 px-1 py-px font-sans text-[10px] font-semibold uppercase text-amber-700 dark:text-amber-400"
    data-testid="control-plane-version-dev"
  >dev</span></span>
</template>

<script setup lang="ts">
/**
 * The control plane's own version, asked of the control plane.
 *
 * Rendered wherever the page names the plane (the header brand and the footer) so the number
 * always comes from the artifact answering the requests. An inference node's version belongs to
 * the Servers page instead, per node, and the two numbers are only expected to match when both
 * planes are on the same release.
 */
import { computed } from 'vue'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import { controlPlaneVersionLabel, controlPlaneVersionTooltip } from '@/utils/controlPlaneVersion'

/** The control plane's answer, shared with the feature flags: one request per page load.
 * A development checkout gets a "dev" badge, so it is never mistaken for an installed one. */
const { reportedVersion, developmentCheckout, failureDetail } = useControlPlaneFacts()

const label = computed(() => controlPlaneVersionLabel(reportedVersion.value))
const tooltip = computed(() => {
  const versionTooltip = controlPlaneVersionTooltip(reportedVersion.value, failureDetail.value)
  return developmentCheckout.value
    ? `${versionTooltip}, running from a development checkout`
    : versionTooltip
})
</script>
