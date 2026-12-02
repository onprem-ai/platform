<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="max-w-3xl max-h-[85vh] overflow-y-auto">
      <DialogHeader>
        <DialogTitle>Container verification · {{ nodeName }}</DialogTitle>
        <DialogDescription>
          Starts a temporary container, requests this inference node's GPUs, confirms they are
          visible inside it, and removes the container. This diagnostic does not change the
          node's execution class.
        </DialogDescription>
      </DialogHeader>

      <div class="space-y-4">
        <div
          v-if="!supported"
          class="rounded-md border border-amber-500/40 bg-amber-500/10 p-4 text-sm"
        >
          <div class="font-medium text-amber-700 dark:text-amber-300">
            Control-plane verification is not available
          </div>
          <p class="mt-1 text-muted-foreground">
            This inference node does not advertise the control-plane diagnostic capability yet.
            Until the diagnostic contract is deployed, run
            <code class="rounded bg-muted px-1 py-0.5">onprem-ai-node doctor --verify-containers</code>
            directly on the inference node.
          </p>
        </div>

        <div v-if="result?.state === 'running'" class="flex items-center gap-2 rounded-md border p-4">
          <Loader2 class="h-4 w-4 animate-spin" />
          <span class="text-sm font-medium">Verifying GPU access inside a container…</span>
        </div>

        <template v-if="result?.state === 'completed'">
          <div
            class="rounded-md border p-4"
            :class="result.succeeded
              ? 'border-emerald-500/40 bg-emerald-500/10'
              : 'border-destructive/50 bg-destructive/10'"
          >
            <div class="font-medium" :class="result.succeeded ? 'text-emerald-700 dark:text-emerald-300' : 'text-destructive'">
              {{ result.succeeded ? 'Container verification passed' : 'Container verification failed' }}
            </div>
            <div v-if="result.reason_code" class="mt-1 font-mono text-xs">
              {{ result.reason_code }}
            </div>
            <p v-if="result.message" class="mt-2 whitespace-pre-wrap break-words text-sm text-muted-foreground">
              {{ result.message }}
            </p>
          </div>

          <div class="overflow-hidden rounded-md border">
            <table class="w-full text-sm">
              <thead>
                <tr>
                  <th class="px-4 py-2 text-left font-medium">Check</th>
                  <th class="w-24 px-4 py-2 text-left font-medium">Result</th>
                  <th class="px-4 py-2 text-left font-medium">Detail</th>
                  <th class="w-24 px-4 py-2 text-right font-medium">Time</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="check in result.checks" :key="check.name" class="border-t align-top">
                  <td class="px-4 py-2 font-mono text-xs">{{ check.name }}</td>
                  <td class="px-4 py-2">
                    <Badge :variant="check.result === 'failed' ? 'destructive' : 'outline'">
                      {{ check.result }}
                    </Badge>
                  </td>
                  <td class="max-w-md px-4 py-2 text-xs text-muted-foreground whitespace-pre-wrap break-words">
                    {{ check.detail || 'not reported' }}
                  </td>
                  <td class="px-4 py-2 text-right tabular-nums text-xs text-muted-foreground">
                    {{ check.elapsed_milliseconds }} ms
                  </td>
                </tr>
              </tbody>
            </table>
          </div>

          <div class="rounded-md border p-3 text-sm">
            <div class="font-medium">Temporary container cleanup</div>
            <div class="mt-1 text-muted-foreground">
              <template v-if="result.container_removed === true">Container removed.</template>
              <template v-else-if="result.container_removed === false">
                Container removal failed: {{ result.container_removal_detail || 'No detail was reported.' }}
              </template>
              <template v-else>No container was created.</template>
            </div>
          </div>
        </template>

        <div v-if="requestError" class="rounded-md border border-destructive/50 bg-destructive/10 p-4">
          <div class="text-sm font-medium text-destructive">Could not start container verification</div>
          <p class="mt-1 whitespace-pre-wrap break-words text-sm text-destructive">{{ requestError }}</p>
        </div>

        <div class="flex justify-end gap-2 border-t pt-4">
          <Button variant="outline" @click="emit('update:open', false)">Close</Button>
          <Button
            :disabled="!supported || result?.state === 'running' || starting"
            @click="emit('run')"
          >
            <Loader2 v-if="starting" class="mr-2 h-4 w-4 animate-spin" />
            {{ result?.state === 'completed' ? 'Run again' : 'Run verification' }}
          </Button>
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { Loader2 } from 'lucide-vue-next'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import type { DockerContainerVerificationResult } from '@/types'

defineProps<{
  open: boolean
  nodeName: string
  supported: boolean
  starting: boolean
  requestError: string | null
  result: DockerContainerVerificationResult | null
}>()

const emit = defineEmits<{
  'update:open': [value: boolean]
  run: []
}>()
</script>
