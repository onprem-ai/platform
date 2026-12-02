<script lang="ts" setup>
import type { ToasterProps } from "vue-sonner"
import { reactiveOmit } from "@vueuse/core"
import { Loader2Icon, XIcon } from "lucide-vue-next"
import { Toaster as Sonner } from "vue-sonner"

// Keep dismissal controls consistent and allow drag-selection of text on every toast.
//
// No outcome icon on any toast: success, error, warning and info toasts carry their
// meaning in their words (and richColors), so the icon slots below are empty and the
// icon box is hidden for them. This is the one place that decides it; no toast sets an
// icon of its own. A loading toast keeps its spinner, which shows progress, not an
// outcome.
const props = withDefaults(defineProps<ToasterProps>(), {
  closeButton: true,
  closeButtonPosition: "top-right",
  swipeDirections: () => [],
})
const delegatedProps = reactiveOmit(props, "toastOptions")
</script>

<template>
  <Sonner
    class="toaster group"
    :toast-options="{
      classes: {
        toast: 'group toast group-[.toaster]:bg-background group-[.toaster]:text-foreground group-[.toaster]:border-border group-[.toaster]:shadow-lg',
        // The icon box, hidden for every outcome type; a loading toast shows it.
        icon: 'group-data-[type=success]:hidden group-data-[type=error]:hidden group-data-[type=warning]:hidden group-data-[type=info]:hidden',
        description: 'group-[.toast]:text-muted-foreground',
        actionButton:
          'group-[.toast]:bg-primary group-[.toast]:text-primary-foreground',
        cancelButton:
          'group-[.toast]:bg-muted group-[.toast]:text-muted-foreground',
      },
    }"
    v-bind="delegatedProps"
  >
    <!-- An element with nothing in it: an empty slot would fall back to vue-sonner's
         own icon, so each outcome slot renders a node that draws nothing. -->
    <template #success-icon><span data-toast-icon-none /></template>
    <template #error-icon><span data-toast-icon-none /></template>
    <template #info-icon><span data-toast-icon-none /></template>
    <template #warning-icon><span data-toast-icon-none /></template>
    <template #loading-icon>
      <div>
        <Loader2Icon class="size-4 animate-spin" />
      </div>
    </template>
    <template #close-icon>
      <XIcon class="size-4" />
    </template>
  </Sonner>
</template>
