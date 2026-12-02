<script lang="ts" setup>
import type { ToastBodyButton } from "./toastBody"

// A toast's message with its actions in a row below it. The actions are ours,
// not the toast library's `action` and `cancel`: the library closes the toast
// after either of those is clicked (and offers no way to stop it for
// `cancel`), while a toast here closes only through its close button.
// They are drawn as plain underlined links, not with the library's button look
// (no `data-button`): a hover changes only their opacity, never their size, so
// the text around them does not move.
defineProps<{
  text: string
  buttons: ToastBodyButton[]
}>()
</script>

<template>
  <div class="toast-body">
    <div>{{ text }}</div>
    <div class="toast-body-buttons">
      <button
        v-for="button in buttons"
        :key="button.label"
        type="button"
        class="toast-body-link"
        :data-primary="button.primary ? '' : undefined"
        :disabled="Boolean(button.unavailableReason)"
        :title="button.unavailableReason ?? undefined"
        :aria-description="button.unavailableReason ?? undefined"
        @click="button.onClick"
      >
        {{ button.label }}
      </button>
    </div>
  </div>
</template>

<style scoped>
.toast-body-buttons {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-start;
  gap: 16px;
  margin-top: 8px;
}

.toast-body-buttons:empty {
  display: none;
}

/* A link look with a fixed box: the same font, weight and padding in every
 * state, so nothing in the toast changes size on hover. */
.toast-body-link {
  all: unset;
  cursor: pointer;
  font: inherit;
  font-size: 12px;
  font-weight: 500;
  line-height: 1.4;
  color: inherit;
  opacity: 0.85;
  text-decoration: underline;
  text-underline-offset: 2px;
  transition: opacity 120ms ease-out;
}

.toast-body-link:hover {
  opacity: 1;
}

.toast-body-link:focus-visible {
  outline: 1px solid currentColor;
  outline-offset: 2px;
  border-radius: 2px;
}

.toast-body-link:disabled {
  cursor: not-allowed;
  opacity: 0.45;
}
</style>
