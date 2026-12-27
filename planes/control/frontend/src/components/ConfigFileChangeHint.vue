<!-- How to change settings that live in a control-plane machine's config file. -->
<template>
  <div class="space-y-2">
    <p class="text-xs text-muted-foreground">
      Change it under Network settings on this page, or on the machine itself: set {{ settings }} in
      <code class="select-text break-words">/etc/onprem-ai/control-plane/config.env</code>, then run:
    </p>
    <CopyValueField
      value="sudo onprem-ai-ctl config apply"
      label="command"
      :test-id="testId"
      :hint="CONFIG_APPLY_HINT"
    />
  </div>
</template>

<script setup lang="ts">
import CopyValueField from '@/components/CopyValueField.vue'

const CONFIG_APPLY_HINT =
  'It checks the whole file first: a file with a mistake changes nothing. Then it starts again every service whose settings changed. To see first what would change, run: sudo onprem-ai-ctl config check. Each control plane machine has its own config file.'

defineProps<{
  /** The settings' names, as they stand in the sentence. */
  settings: string
  testId: string
}>()
</script>
