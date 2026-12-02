<template>
  <Dialog :open="open" @update:open="(value: boolean) => emit('update:open', value)">
    <DialogContent class="max-w-6xl max-h-[85vh] overflow-y-auto">
      <DialogHeader>
        <DialogTitle>Issued certificates: history</DialogTitle>
        <DialogDescription>
          Every certificate the control plane stored, newest first, including revoked and expired ones.
        </DialogDescription>
      </DialogHeader>
      <ApiFailureMessage
        v-if="loadError !== null"
        :failure="loadError"
        data-testid="certificates-history-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <table class="w-full text-xs">
        <thead>
          <tr class="text-left text-muted-foreground">
            <th class="py-1 pr-2 font-normal">For</th>
            <th class="py-1 pr-2 font-normal">Issued by</th>
            <th class="py-1 pr-2 font-normal">Serial number</th>
            <th class="py-1 pr-2 font-normal">Issued at</th>
            <th class="py-1 pr-2 font-normal">Valid from</th>
            <th class="py-1 pr-2 font-normal">Expires</th>
            <th class="py-1 pr-2 font-normal">Revoked at</th>
            <th class="py-1 font-normal">State</th>
          </tr>
        </thead>
        <tbody>
          <tr v-if="certificates.length === 0">
            <td colspan="8" class="py-1 text-muted-foreground" data-testid="certificates-history-empty">
              {{ emptyText }}
            </td>
          </tr>
          <tr
            v-for="certificate in certificates"
            :key="certificate.issued_certificate_id"
            data-testid="certificates-history-row"
            :title="`Issued certificate ID: ${certificate.issued_certificate_id}`"
          >
            <td class="py-1 pr-2">{{ certificateFor(certificate) }}</td>
            <td class="py-1 pr-2">{{ issuedBy(certificate) }}</td>
            <td class="py-1 pr-2 font-mono break-all select-text" data-testid="certificates-history-serial">{{ certificate.serial_number }}</td>
            <td class="py-1 pr-2">{{ formatDateTime(certificate.issued_at) }}</td>
            <td class="py-1 pr-2">{{ formatDateTime(certificate.not_valid_before) }}</td>
            <td class="py-1 pr-2">{{ formatDateTime(certificate.not_valid_after) }}</td>
            <td class="py-1 pr-2" data-testid="certificates-history-revoked-at">{{ formatDateTime(certificate.revoked_at) }}</td>
            <td class="py-1" :class="stateClass(certificate)" data-testid="certificates-history-state">{{ certificate.state_detail }}</td>
          </tr>
        </tbody>
      </table>
      <DialogFooter>
        <Button variant="outline" @click="emit('update:open', false)">Close</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureWithDiagnosticsOf, type ApiFailure } from '@/utils/error'
import { getCertificates, type IssuedCertificateView } from '@/utils/certificateCommands'
import { certificateFor, issuedBy } from '@/utils/issuedCertificateLabels'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

const ABSENT = 'N/A'

const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ 'update:open': [value: boolean] }>()

const certificates = ref<IssuedCertificateView[]>([])
const loading = ref(false)
const loadError = ref<ApiFailure | null>(null)

const emptyText = computed(() => {
  if (loading.value) return 'Loading...'
  if (loadError.value !== null) return ABSENT
  return 'No certificate is stored yet.'
})

async function load(): Promise<void> {
  loading.value = true
  try {
    certificates.value = (await getCertificates(true)).issued_certificates
    loadError.value = null
  } catch (error: unknown) {
    certificates.value = []
    loadError.value = apiFailureWithDiagnosticsOf(error, 'The certificate history could not be read')
  } finally {
    loading.value = false
  }
}

watch(
  () => props.open,
  (open) => {
    if (open) void load()
  },
  { immediate: true },
)

function stateClass(certificate: IssuedCertificateView): string {
  if (certificate.state === 'expiring') return 'text-amber-600'
  if (certificate.state === 'revoked' || certificate.state === 'expired') return 'text-muted-foreground'
  return ''
}

function formatDateTime(value: string | null): string {
  return value === null ? ABSENT : new Date(value).toLocaleString()
}
</script>
