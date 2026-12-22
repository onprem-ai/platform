<!-- src/components/AllowedSourceRangesField.vue -->
<template>
  <div class="flex flex-col gap-1 text-sm">
    <span class="flex items-center gap-1">
      <Label :for="inputId">Allowed IPs:</Label>
      <InfoHint
        :text="explanation"
        label="About Allowed IPs"
        data-testid="control-plane-api-key-allowed-source-ranges-info"
      />
    </span>
    <Textarea
      :id="inputId"
      :model-value="modelValue"
      rows="2"
      class="font-mono text-xs"
      placeholder="203.0.113.7, 10.20.0.0/16"
      spellcheck="false"
      autocomplete="off"
      data-testid="control-plane-api-key-allowed-source-ranges"
      :disabled="disabled"
      :aria-describedby="`${inputId}-meaning`"
      @update:model-value="(text: string | number) => emit('update:modelValue', String(text))"
    />
    <div class="flex flex-wrap items-center gap-2">
      <!-- The person's own address is the control plane's answer, never detected here.
           Always drawn: a spinner until it answered, disabled with the reason when it
           could not tell. -->
      <Button
        type="button"
        variant="outline"
        size="sm"
        data-testid="control-plane-api-key-use-own-address"
        :disabled="disabled || requestSourceAddress === null"
        @click="fillInOwnAddress"
      >
        <Loader2
          v-if="!requestSourceAddressAnswered"
          class="animate-spin"
          aria-label="Loading"
        />
        Use my address
        <code
          v-if="requestSourceAddress !== null"
          class="font-mono"
          data-testid="control-plane-api-key-own-address"
        >{{ requestSourceAddress }}</code>
      </Button>
      <InfoHint
        v-if="requestSourceAddressAnswered && requestSourceAddress === null"
        :text="OWN_ADDRESS_NOT_KNOWN"
        data-testid="control-plane-api-key-own-address-not-known"
      />
      <Button
        type="button"
        variant="outline"
        size="sm"
        data-testid="control-plane-api-key-remove-address-limit"
        :disabled="disabled"
        @click="emit('update:modelValue', '')"
      >
        Remove the limit
      </Button>
    </div>
    <!-- The one line under the field, with words only when the field is empty: an
         empty field is a choice, and the key then works from any address. With
         addresses in the field the field says it all, and the line is empty (the human
         directing the UI asked for that). The explanation is behind the info icon. -->
    <span
      :id="`${inputId}-meaning`"
      class="text-xs font-medium"
      data-testid="control-plane-api-key-allowed-source-ranges-meaning"
    >{{ allowedSourceRangesOfText(modelValue) === null ? 'No limit: works from any address.' : '' }}</span>
  </div>
</template>

<script setup lang="ts">
/**
 * The "Allowed IPs" field of a control plane API key: the network addresses or ranges
 * the key works from, as text the person edits. Shared by the create dialog of the MCP
 * access page and the agent access confirm page.
 *
 * The field holds text and checks nothing: `allowedSourceRangesOfText`
 * (`utils/controlPlaneApiKeyForm.ts`) turns it into the create request's
 * `allowed_source_ranges`, and the control plane validates the entries. The person's
 * own address is `request_source_address` of the key list, the address the control
 * plane saw the browser's request come from.
 *
 * Under the field is one line, what the text means as it stands. How to fill the
 * field in is behind the info icon beside the label, with whatever the parent adds
 * about its own form (`additionalExplanation`).
 */
import { computed, useId } from 'vue'
import { Loader2 } from 'lucide-vue-next'

import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { allowedSourceRangesOfText } from '@/utils/controlPlaneApiKeyForm'

const props = withDefaults(
  defineProps<{
    modelValue: string
    /** The address the control plane saw this browser's request come from; null
     * before it answered, and when it could not tell. */
    requestSourceAddress: string | null
    /** Whether the control plane has answered `requestSourceAddress`. */
    requestSourceAddressAnswered: boolean
    disabled?: boolean
    /** A sentence the parent adds to the info icon's explanation: a rule of its own
     * form about this field. */
    additionalExplanation?: string
  }>(),
  { disabled: false, additionalExplanation: '' },
)

const emit = defineEmits<{ (event: 'update:modelValue', text: string): void }>()

const OWN_ADDRESS_NOT_KNOWN =
  'The control plane could not tell which address this browser reaches it from. Enter the address yourself.'

/** How to fill the field in: what the info icon beside the label opens. */
const HOW_TO_FILL_IN =
  'Network addresses or ranges, one per line or separated by commas. A request from any '
  + 'other address is refused. Empty: it works from any address.'
const explanation = computed(() =>
  props.additionalExplanation === '' ? HOW_TO_FILL_IN : `${HOW_TO_FILL_IN}\n${props.additionalExplanation}`,
)

const inputId = useId()

function fillInOwnAddress(): void {
  if (props.requestSourceAddress === null) return
  emit('update:modelValue', props.requestSourceAddress)
}
</script>
