<script setup lang="ts">
import { computed } from 'vue'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

const props = defineProps<{
  errorCount: number | null
  errorTypes: Record<string, number> | null
}>()

const EXPECTED_ERRORS = new Set([
  'AgentTimeoutError',
  'VerifierTimeoutError',
  'RewardFileNotFoundError',
  'RewardFileEmptyError',
  'VerifierOutputParseError',
])

const UNEXPECTED_ERRORS = new Set([
  'BadRequestError',
  'BadGatewayError',
  'CancelledError',
  'RuntimeError',
  'InternalServerError',
  'ServiceUnavailableError',
  'RateLimitError',
  'ConnectionError',
  'APIConnectionError',
])

interface ErrorGroup {
  label: string
  entries: { name: string; count: number }[]
  total: number
}

const errorGroups = computed<ErrorGroup[]>(() => {
  if (!props.errorTypes) return []

  const expected: ErrorGroup = { label: 'Expected (terminal)', entries: [], total: 0 }
  const unexpected: ErrorGroup = { label: 'Unexpected (transient)', entries: [], total: 0 }
  const other: ErrorGroup = { label: 'Other', entries: [], total: 0 }

  for (const [name, count] of Object.entries(props.errorTypes)) {
    const entry = { name, count }
    if (EXPECTED_ERRORS.has(name)) {
      expected.entries.push(entry)
      expected.total += count
    } else if (UNEXPECTED_ERRORS.has(name)) {
      unexpected.entries.push(entry)
      unexpected.total += count
    } else {
      other.entries.push(entry)
      other.total += count
    }
  }

  return [expected, unexpected, other].filter(g => g.entries.length > 0)
})

const hasErrorTypes = computed(() =>
  props.errorTypes !== null
  && props.errorTypes !== undefined
  && Object.keys(props.errorTypes).length > 0,
)
</script>

<template>
  <!-- No errors or no breakdown available — render plain text -->
  <span v-if="!hasErrorTypes || !errorCount">
    <slot />
  </span>

  <!-- Has error breakdown — wrap in tooltip -->
  <Tooltip v-else>
    <TooltipTrigger as-child>
      <span class="cursor-default underline decoration-dotted underline-offset-2">
        <slot />
      </span>
    </TooltipTrigger>
    <TooltipContent side="bottom" class="max-w-xs">
      <div class="space-y-2">
        <template v-for="group in errorGroups" :key="group.label">
          <div>
            <div class="text-xs font-medium text-muted-foreground mb-0.5">
              {{ group.label }} ({{ group.total }})
            </div>
            <div v-for="entry in group.entries" :key="entry.name" class="flex justify-between gap-4 text-xs font-mono">
              <span>{{ entry.name }}</span>
              <span class="text-muted-foreground">{{ entry.count }}</span>
            </div>
          </div>
        </template>
      </div>
    </TooltipContent>
  </Tooltip>
</template>
