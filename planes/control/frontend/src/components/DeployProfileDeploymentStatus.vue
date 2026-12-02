<!-- src/components/DeployProfileDeploymentStatus.vue -->
<template>
  <RouterLink
    v-if="line !== null"
    data-testid="deploy-profile-deployment-status"
    :to="{ name: RouteNames.Servers }"
    :title="line.title"
    class="flex w-full items-center justify-center gap-2 hover:underline"
    :class="[compact ? 'text-sm' : 'px-4 py-1.5 text-sm', line.textClass]"
  >
    <component :is="line.icon" class="h-4 w-4 flex-shrink-0" :class="line.iconClass" />
    <span class="truncate">{{ line.text }}</span>
  </RouterLink>
</template>

<script setup lang="ts">
/**
 * The one line a deploy profile shows about where it is deployed.
 *
 * Precedence is failure first: a model that runs on one inference node and failed on
 * another has a problem an operator must see, and the running copy is visible on that
 * node's server card anyway. Then deploying, then deployed. The complete failure text
 * lives in the title so nothing is lost from a one-line summary; the server card
 * shows it in full.
 *
 * One deploy profile can back several services, so a node running more than one of
 * them is named once with its count (`gpu-host-01 x2`) rather than repeated, which
 * would read as several nodes.
 */
import { computed, type Component } from 'vue'
import { AlertTriangle, Loader2, PauseCircle, Rocket } from 'lucide-vue-next'
import { RouteNames } from '@/router/route-names'
import type {
  DeployProfileDeploymentState,
  DeployProfileNodeReference,
} from '@/utils/inferenceServiceReplicaPhases'

const props = withDefaults(
  defineProps<{ state: DeployProfileDeploymentState; compact?: boolean }>(),
  { compact: false },
)

interface StatusLine {
  icon: Component
  iconClass: string
  textClass: string
  text: string
  title: string
}

/** Nodes named once each, with the number of replicas of this profile where it is >1. */
const namedNodes = (entries: DeployProfileNodeReference[]): string =>
  entries
    .map((entry) =>
      entry.replicaCount > 1
        ? `${entry.inferenceNodeDisplayName} x${entry.replicaCount}`
        : entry.inferenceNodeDisplayName,
    )
    .join(', ')

const totalReplicas = (entries: DeployProfileNodeReference[]): number =>
  entries.reduce((total, entry) => total + entry.replicaCount, 0)

const line = computed<StatusLine | null>(() => {
  const { failedOn, deployingOn, deployedOn, otherOn } = props.state
  if (failedOn.length > 0) {
    return {
      icon: AlertTriangle,
      iconClass: '',
      textClass: 'text-destructive',
      text: `Deploy failed on ${failedOn.map((entry) => entry.inferenceNodeDisplayName).join(', ')}`,
      title: failedOn
        .map((entry) => `${entry.inferenceNodeDisplayName}: ${entry.message}`)
        .join('\n'),
    }
  }
  if (deployingOn.length > 0) {
    return {
      icon: Loader2,
      iconClass: 'animate-spin',
      textClass: 'text-muted-foreground',
      text: 'Deploying...',
      title: `Deploying on ${namedNodes(deployingOn)}`,
    }
  }
  if (otherOn.length > 0) {
    // STOPPING, STOPPED, or a phase name this frontend does not carry -- not
    // "deploying", so no spinner, and not silently folded into "Deployed".
    const byPhaseLabel = new Map<string, DeployProfileNodeReference[]>()
    for (const entry of otherOn) {
      const nodes = byPhaseLabel.get(entry.phaseLabel) ?? []
      nodes.push(entry)
      byPhaseLabel.set(entry.phaseLabel, nodes)
    }
    const text = [...byPhaseLabel.entries()]
      .map(([phaseLabel, nodes]) => `${phaseLabel} on ${namedNodes(nodes)}`)
      .join('; ')
    return {
      icon: PauseCircle,
      iconClass: '',
      textClass: 'text-muted-foreground',
      text,
      title: text,
    }
  }
  if (deployedOn.length > 0) {
    const replicas = totalReplicas(deployedOn)
    return {
      icon: Rocket,
      iconClass: '',
      textClass: 'text-primary',
      text:
        `Deployed on ${deployedOn.length} inference node${deployedOn.length === 1 ? '' : 's'}`
        + (replicas > deployedOn.length ? ` · ${replicas} replicas` : ''),
      title: `Deployed on ${namedNodes(deployedOn)}`,
    }
  }
  return null
})
</script>
