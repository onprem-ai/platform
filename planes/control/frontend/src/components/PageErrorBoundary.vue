<script setup lang="ts">
// The routed page's error boundary. A page whose render throws would leave the main
// area blank; this boundary draws in its place what happened and the error report's id,
// so the person has something to send, and the header, the navigation and every other
// page keep working. The crash is reported once (utils/crashHandlers.ts) and stops here
// (onErrorCaptured returns false), so the app handler does not report it a second time.
// Moving to another page clears it: App.vue passes the page's key, and a new key drops
// the failure. The boundary itself is never re-created on navigation, so the KeepAlive
// inside it, and the pages it keeps, survive.
import { onErrorCaptured, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Card, CardContent } from '@/components/ui/card'
import CopyButton from '@/components/CopyButton.vue'
import { reportCrash } from '@/utils/crashHandlers'
import { errorReportDetailPath } from '@/utils/errorReports'

const router = useRouter()

interface PageFailure {
  message: string
  errorReportId: string
  /** null while the report is being saved or once it is; the reason when it was not. */
  notSavedReason: string | null
  saved: boolean
}

const props = defineProps<{
  /** The page shown: a failure belongs to the page it was caught on. */
  pageKey?: string
}>()

const failure = ref<PageFailure | null>(null)

// Another page: the failure of the previous one is gone with it.
watch(
  () => props.pageKey,
  () => {
    failure.value = null
  },
)

onErrorCaptured((error, instance) => {
  const crash = reportCrash(
    error,
    { stage: 'render', component: instance?.$options.name ?? instance?.$options.__name ?? null },
    router,
  )
  failure.value = {
    message: error instanceof Error && error.message !== '' ? `${error.name}: ${error.message}` : String(error),
    errorReportId: crash.errorReportId,
    notSavedReason: null,
    saved: false,
  }
  void crash.stored.then((reason) => {
    if (failure.value?.errorReportId !== crash.errorReportId) return
    failure.value = { ...failure.value, saved: reason === null, notSavedReason: reason }
  })
  console.error(error)
  return false
})
</script>

<template>
  <Card v-if="failure !== null" class="border-destructive/50" data-testid="page-error-boundary">
    <CardContent class="space-y-3 py-6 text-sm">
      <p class="font-medium">This page could not be drawn.</p>
      <p class="font-mono text-xs text-muted-foreground" data-testid="page-error-message">{{ failure.message }}</p>
      <p>
        It is not something you did. Reload the page; if it stays, give support the error report id
        <span class="inline-flex items-center gap-1 font-mono" data-testid="page-error-report-id">
          {{ failure.errorReportId }}
          <CopyButton :value="failure.errorReportId" label="the error report id" />
        </span>.
      </p>
      <p class="text-xs text-muted-foreground" data-testid="page-error-report-state">
        <template v-if="failure.notSavedReason !== null">
          No error report could be saved: {{ failure.notSavedReason }}. The failure is in the
          browser's console under that id.
        </template>
        <template v-else-if="failure.saved">
          The error report is saved in this platform's error report list; nothing is sent anywhere
          else.
          <RouterLink class="underline" :to="errorReportDetailPath(failure.errorReportId)">Open the error report</RouterLink>.
        </template>
        <template v-else>The error report is being saved.</template>
      </p>
    </CardContent>
  </Card>
  <slot v-else />
</template>
