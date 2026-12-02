<template>
  <DropdownMenu @update:open="onMenuOpen">
    <DropdownMenuTrigger as-child>
      <Button variant="ghost" size="icon" class="h-7 w-7" title="Copy with API gateway key">
        <Copy class="h-3.5 w-3.5" />
      </Button>
    </DropdownMenuTrigger>
    <!-- z-[60] renders above dialog overlay (z-50) and dialog content (z-[51]) -->
    <DropdownMenuContent align="end" class="z-[60]">
      <DropdownMenuLabel class="text-xs text-muted-foreground">Copy with key</DropdownMenuLabel>
      <DropdownMenuSeparator />
      <template v-if="auth.can('api-gateway-keys:reveal')">
        <DropdownMenuItem
          v-for="key in storedKeyOptions"
          :key="key.api_gateway_key_id"
          @click="copyWithStoredKey(key)"
        >
          <Lock class="h-3.5 w-3.5 mr-2" />
          {{ key.name }}
        </DropdownMenuItem>
        <div
          v-if="storedKeyOptions.length === 0"
          class="px-2 py-1.5 text-xs text-muted-foreground"
        >
          No keys with a stored secret yet
        </div>
        <DropdownMenuSeparator v-if="storedKeyOptions.length > 0" />
      </template>
      <DropdownMenuItem @click="$emit('copy', undefined)">
        <Copy class="h-3.5 w-3.5 mr-2" />
        Copy with placeholder
      </DropdownMenuItem>
    </DropdownMenuContent>
  </DropdownMenu>
</template>

<script setup lang="ts">
/**
 * Copying a snippet with a real key is a deliberate act, never the default: the
 * placeholder is always offered, and a working secret only ever enters by an
 * administrator's pick of a key whose maker opted in to a stored copy -- reading
 * one back is the reveal command, so the offer cannot widen past who can use it.
 *
 * The list is fetched as the menu opens, so a key revoked since the last open is
 * never offered and a newly stored one appears; the reveal happens on the pick,
 * and the value is handed straight to the copy, never kept here.
 */

import { computed, ref } from 'vue'
import { Copy, Lock } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { useApiKeys, type ApiGatewayKeyView } from '@/composables/useApiKeys'
import { useAuthStore } from '@/stores/auth'
import { showFailureToast } from '@/utils/error'

const emit = defineEmits<{
  copy: [key?: string]
}>()

const auth = useAuthStore()
// The service keys too: the playground's own stored key is one of them.
const { apiKeys, fetchApiKeys, revealApiSecret } = useApiKeys(
  ref({ includeRevoked: false, includeSystem: true }),
)

/** What the menu offers: active keys whose administrator opted in to a copy. */
const storedKeyOptions = computed(() =>
  apiKeys.value.filter((key) => key.secret_stored && key.revoked_at === null),
)

function onMenuOpen(open: boolean): void {
  // A fresh open deserves a fresh list; the offer only exists where the reveal it
  // depends on is allowed.
  if (open && auth.can('api-gateway-keys:reveal')) void fetchApiKeys()
}

async function copyWithStoredKey(key: ApiGatewayKeyView): Promise<void> {
  try {
    const revealed = await revealApiSecret(key.api_gateway_key_id)
    emit('copy', revealed.key)
  } catch (error: unknown) {
    showFailureToast(`Could not read the stored secret of "${key.name}"`, error)
  }
}
</script>
