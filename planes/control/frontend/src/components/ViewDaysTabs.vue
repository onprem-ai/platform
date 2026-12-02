<template>
  <!-- The time range of the time-series pages (Status, Usage): the same Tabs
       strip every other page switches its views with. -->
  <Tabs
    :model-value="modelValue"
    @update:model-value="(value) => emit('update:modelValue', Number(value) as ViewDays)"
  >
    <TabsList data-testid="view-days-tabs">
      <TabsTrigger
        v-for="option in VIEW_DAYS_OPTIONS"
        :key="option.days"
        :value="option.days"
        :data-testid="`view-days-tab-${option.days}`"
      >
        {{ option.label }}
      </TabsTrigger>
    </TabsList>
  </Tabs>
</template>

<script setup lang="ts">
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { VIEW_DAYS_OPTIONS, type ViewDays } from '@/composables/useViewDays'

defineProps<{ modelValue: ViewDays }>()
const emit = defineEmits<{ 'update:modelValue': [value: ViewDays] }>()
</script>
