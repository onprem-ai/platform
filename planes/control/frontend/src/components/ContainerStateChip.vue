<template>
  <Badge :variant="chipVariant" :title="tipText" class="justify-center flex-shrink-0">
    {{ state || 'unknown' }}
  </Badge>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Badge } from '@/components/ui/badge'

// Docker container state as reported verbatim by the backend runtime
// endpoint (created | running | paused | restarting | removing | exited |
// dead). Deliberately NOT DeployStateChip: that chip's vocabulary is the
// app-level deploy_state where 'running' means "operation in progress" --
// reusing it here would merge two different mechanisms into one label
// (observability-ui-design handbook). The chip shows the exact machine
// state string; the tooltip carries the full status/health detail.
const props = defineProps<{
  state: string
  status?: string
  health?: string
}>()

const chipVariant = computed(() => {
  switch (props.state) {
    case 'running': return 'default'
    case 'restarting': return 'warning'
    case 'removing': return 'warning'
    case 'paused': return 'secondary'
    case 'exited': return 'secondary'
    case 'created': return 'outline'
    case 'dead': return 'destructive'
    default: return 'outline'
  }
})

const tipText = computed(() => {
  const parts = [`state=${props.state || 'unknown'}`]
  if (props.status) parts.push(`status=${props.status}`)
  if (props.health) parts.push(`health=${props.health}`)
  return parts.join(' ')
})
</script>
