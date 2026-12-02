<!-- src/components/ApiFailureMessage.vue -->
<template>
  <div class="select-text whitespace-pre-wrap break-words">
    <span data-testid="api-failure-message">{{ failure.message }}</span>
    <!-- The report line belongs to a failure that wrote a report; a failure that
         wrote none has no report to name (a container whose subject is absent). -->
    <span
      v-if="failure.errorReportId !== null"
      data-testid="api-failure-error-report"
      class="mt-1 flex flex-wrap items-center gap-x-2"
    >
      <span>Error report <code class="font-mono">{{ failure.errorReportId }}</code></span>
      <RouterLink
        data-testid="api-failure-open-error-report"
        class="underline underline-offset-2"
        :to="errorReportDetailPath(failure.errorReportId)"
        :title="`Error report ${failure.errorReportId}: open it, or send the id to support`"
      >Open error report</RouterLink>
    </span>
  </div>
</template>

<script setup lang="ts">
/**
 * One failed request, as an inline surface shows it: the control plane's sentence and,
 * whenever the answer carried one, the error report's id and a link that opens it
 * (DEVELOPMENT.md, UI: a reported failure carries its report). The caller styles the
 * box through its own class and data-testid, which land on the root element.
 */
import { RouterLink } from 'vue-router'
import type { ApiFailure } from '@/utils/error'
import { errorReportDetailPath } from '@/utils/errorReports'

defineProps<{ failure: ApiFailure }>()
</script>
