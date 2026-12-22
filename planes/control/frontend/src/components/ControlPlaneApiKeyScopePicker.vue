<!-- src/components/ControlPlaneApiKeyScopePicker.vue -->
<template>
  <div class="flex flex-col gap-4">
    <!-- One filter for both permission lists below: a ticked permission the filter
         hides stays ticked, and the line under the field counts them. -->
    <label class="flex flex-col gap-1 text-sm">
      Filter permissions
      <Input
        v-model="scopeFilter"
        type="search"
        placeholder="prometheus"
        data-testid="control-plane-api-key-scope-filter"
        :disabled="disabled"
        @keydown.enter.prevent
      />
      <span
        v-if="hiddenChosenScopeCount > 0"
        class="text-xs text-muted-foreground"
        data-testid="control-plane-api-key-scope-filter-hidden-chosen"
      >{{ hiddenChosenScopeCount }} ticked
        {{ hiddenChosenScopeCount === 1 ? 'permission is' : 'permissions are' }}
        hidden by the filter and stay chosen.</span>
    </label>
    <!-- What the key may do: within the account's roles, never more. The permissions
         offered are the signed-in account's own, as the control plane answered them,
         ordinary and privileged apart; each list is always drawn, the ordinary one
         disabled while the key may do everything. -->
    <fieldset class="flex flex-col gap-2 text-sm" data-testid="control-plane-api-key-scopes">
      <legend class="mb-1">May do</legend>
      <label class="flex items-center gap-2">
        <input
          type="radio"
          name="control-plane-api-key-scope-choice"
          value="all-of-account"
          :checked="modelValue.choice === 'all-of-account'"
          :disabled="disabled"
          data-testid="control-plane-api-key-scope-all"
          @change="chooseAllOfAccount"
        />
        Everything your roles allow, except the privileged permissions below
      </label>
      <label class="flex items-center gap-2">
        <input
          type="radio"
          name="control-plane-api-key-scope-choice"
          value="read-only"
          :checked="modelValue.choice === 'read-only'"
          :disabled="disabled || choices === null"
          data-testid="control-plane-api-key-scope-read-only"
          @change="chooseReadOnly"
        />
        Read only: every permission that only reads, ticked below; you can change the ticks
      </label>
      <label class="flex items-center gap-2">
        <input
          type="radio"
          name="control-plane-api-key-scope-choice"
          value="chosen"
          :checked="modelValue.choice === 'chosen'"
          :disabled="disabled"
          data-testid="control-plane-api-key-scope-chosen"
          @change="chooseChosen"
        />
        Only the permissions chosen below
      </label>
      <!-- Both always drawn: they tick or clear the permissions the filter shows,
           and one with nothing to do is disabled. -->
      <div class="flex items-center gap-2">
        <Button
          type="button"
          variant="outline"
          size="xs"
          :disabled="!canSelectShownPermissions"
          :aria-label="`Select all ${shownWords}permissions`"
          data-testid="control-plane-api-key-scopes-select-all"
          @click="selectAllShownPermissions"
        >Select all{{ shownSuffix }}</Button>
        <Button
          type="button"
          variant="outline"
          size="xs"
          :disabled="!canUnselectShownPermissions"
          :aria-label="`Unselect all ${shownWords}permissions`"
          data-testid="control-plane-api-key-scopes-unselect-all"
          @click="unselectAllShownPermissions"
        >Unselect all{{ shownSuffix }}</Button>
      </div>
      <div class="grid max-h-40 grid-cols-2 gap-x-3 gap-y-1 overflow-y-auto rounded-md border p-2 text-xs">
        <span
          v-if="choices === null && !choicesFailed"
          class="col-span-2"
          data-testid="control-plane-api-key-scopes-loading"
        ><Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" /></span>
        <span
          v-else-if="choices === null"
          class="col-span-2 text-muted-foreground"
          :title="CHOICES_FAILED_REASON"
          data-testid="control-plane-api-key-scopes-not-answered"
        >N/A</span>
        <template v-else>
          <label
            v-for="permission in filteredPermissionScopeChoices"
            :key="permission"
            class="flex items-center gap-1.5 font-mono"
            :class="ordinaryPermissionsDisabled ? 'opacity-50' : ''"
          >
            <input
              type="checkbox"
              :value="permission"
              :checked="modelValue.chosenPermissions.includes(permission)"
              :disabled="ordinaryPermissionsDisabled"
              :data-testid="`control-plane-api-key-scope-${permission}`"
              @change="togglePermission(permission, $event)"
            />
            {{ permission }}
          </label>
          <span
            v-if="filteredPermissionScopeChoices.length === 0"
            class="col-span-2 text-muted-foreground"
            data-testid="control-plane-api-key-scopes-no-match"
          >No permission matches "{{ scopeFilter.trim() }}".</span>
        </template>
      </div>
      <span class="text-xs text-muted-foreground">
        A key never does more than your roles allow. A key for a program that only
        reads is safer with only the reads it needs.
      </span>
    </fieldset>
    <!-- The privileged permissions: never part of "everything" or "read only", added
         one by one, beside every choice above. Always drawn; with none to offer, the
         absence marker says why. -->
    <fieldset class="flex flex-col gap-2 text-sm" data-testid="control-plane-api-key-privileged-scopes">
      <legend class="mb-1">Also allow (privileged)</legend>
      <!-- Both always drawn: they tick or clear the permissions the filter shows,
           and one with nothing to do is disabled. -->
      <div class="flex items-center gap-2">
        <Button
          type="button"
          variant="outline"
          size="xs"
          :disabled="!canSelectShownPrivilegedPermissions"
          :aria-label="`Select all ${shownWords}privileged permissions`"
          data-testid="control-plane-api-key-privileged-scopes-select-all"
          @click="selectAllShownPrivilegedPermissions"
        >Select all{{ shownSuffix }}</Button>
        <Button
          type="button"
          variant="outline"
          size="xs"
          :disabled="!canUnselectShownPrivilegedPermissions"
          :aria-label="`Unselect all ${shownWords}privileged permissions`"
          data-testid="control-plane-api-key-privileged-scopes-unselect-all"
          @click="unselectAllShownPrivilegedPermissions"
        >Unselect all{{ shownSuffix }}</Button>
      </div>
      <div class="flex max-h-40 flex-col gap-1 overflow-y-auto rounded-md border p-2 text-xs">
        <span
          v-if="choices === null && !choicesFailed"
          data-testid="control-plane-api-key-privileged-scopes-loading"
        ><Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" /></span>
        <span
          v-else-if="choices === null"
          class="text-muted-foreground"
          :title="CHOICES_FAILED_REASON"
          data-testid="control-plane-api-key-privileged-scopes-not-answered"
        >N/A</span>
        <template v-else>
          <label
            v-for="choice in filteredPrivilegedScopeChoices"
            :key="choice.permission"
            class="flex items-start gap-1.5"
          >
            <input
              type="checkbox"
              class="mt-0.5"
              :value="choice.permission"
              :checked="modelValue.chosenPrivilegedPermissions.includes(choice.permission)"
              :disabled="disabled"
              :data-testid="`control-plane-api-key-privileged-scope-${choice.permission}`"
              @change="togglePrivilegedPermission(choice.permission, $event)"
            />
            <span>
              <span class="font-mono">{{ choice.permission }}</span>
              <span class="text-muted-foreground">: {{ choice.description }}</span>
            </span>
          </label>
          <span
            v-if="choices.privileged_scope_choices.length === 0"
            class="text-muted-foreground"
            data-testid="control-plane-api-key-privileged-scopes-none"
          >Your roles hold no privileged permission.</span>
          <span
            v-else-if="filteredPrivilegedScopeChoices.length === 0"
            class="text-muted-foreground"
            data-testid="control-plane-api-key-privileged-scopes-no-match"
          >No privileged permission matches "{{ scopeFilter.trim() }}".</span>
        </template>
      </div>
      <span class="text-xs text-muted-foreground">
        A key reaches these only when they are ticked here. A key that leaks with
        them can create keys, show stored secrets or change accounts: give them only
        to a key that needs them.
      </span>
    </fieldset>
  </div>
</template>

<script setup lang="ts">
/**
 * What a new control plane API key may do: the "May do" choice (everything the
 * account's roles allow, read only, or the permissions ticked), the account's ordinary
 * permissions, and its privileged ones, which are ticked one by one beside every
 * choice. Shared by the create dialog of the MCP access page and the agent access
 * confirm page.
 *
 * The lists are the signed-in account's own, as the key list answered them
 * (`choices`); null means not answered yet (a spinner), or, with `choicesFailed`, that
 * the read failed (the absence marker). "Read only" ticks exactly the control plane's
 * `read_only_scope_choices` and no privileged permission; a tick changed afterwards
 * moves the choice to "Only the permissions chosen below" and keeps the other ticks.
 *
 * One filter narrows both lists. Each list has "Select all" and "Unselect all", which
 * tick or clear the permissions the filter shows and leave the hidden ones as they are.
 *
 * The selection lives in the parent (`v-model`); `scopesOfSelection`
 * (`utils/controlPlaneApiKeyForm.ts`) turns it into the create request's `scopes`.
 */
import { computed, ref } from 'vue'
import { Loader2 } from 'lucide-vue-next'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import type {
  ControlPlaneApiKeyScopeChoices,
  ControlPlaneApiKeyScopeSelection,
} from '@/utils/controlPlaneApiKeyForm'

const props = withDefaults(
  defineProps<{
    modelValue: ControlPlaneApiKeyScopeSelection
    /** What the account may give a key; null until the control plane answered. */
    choices: ControlPlaneApiKeyScopeChoices | null
    /** True when the read of `choices` failed: the lists show the absence marker. */
    choicesFailed?: boolean
    /** Draws every control disabled; the parent shows the reason. */
    disabled?: boolean
  }>(),
  { choicesFailed: false, disabled: false },
)

const emit = defineEmits<{
  (event: 'update:modelValue', selection: ControlPlaneApiKeyScopeSelection): void
}>()

const CHOICES_FAILED_REASON =
  'The control plane did not answer which permissions your account holds.'

/** Narrows both permission lists: a permission whose name holds the text, a
 * privileged one also when its description does; case is ignored. */
const scopeFilter = ref('')
const scopeFilterText = computed(() => scopeFilter.value.trim().toLowerCase())

const filteredPermissionScopeChoices = computed(() =>
  (props.choices?.permission_scope_choices ?? []).filter((permission) =>
    permission.toLowerCase().includes(scopeFilterText.value),
  ),
)
const filteredPrivilegedScopeChoices = computed(() =>
  (props.choices?.privileged_scope_choices ?? []).filter(
    (choice) =>
      choice.permission.toLowerCase().includes(scopeFilterText.value)
      || choice.description.toLowerCase().includes(scopeFilterText.value),
  ),
)

/** The ordinary permissions are part of the key only when a choice sends them. */
const ordinaryPermissionsDisabled = computed(
  () => props.disabled || props.modelValue.choice === 'all-of-account',
)

/** Ticked permissions the filter hides: they stay part of the key. The ordinary ones
 * count only while they are sent. */
const hiddenChosenScopeCount = computed(() => {
  const shown = new Set([
    ...filteredPermissionScopeChoices.value,
    ...filteredPrivilegedScopeChoices.value.map((choice) => choice.permission),
  ])
  const chosen = [
    ...(props.modelValue.choice === 'all-of-account' ? [] : props.modelValue.chosenPermissions),
    ...props.modelValue.chosenPrivilegedPermissions,
  ]
  return chosen.filter((permission) => !shown.has(permission)).length
})

/** With a filter, the two buttons of a list say that they act on what is shown. */
const shownSuffix = computed(() => (scopeFilterText.value === '' ? '' : ' shown'))
const shownWords = computed(() => (scopeFilterText.value === '' ? '' : 'shown '))

const shownPrivilegedPermissions = computed(() =>
  filteredPrivilegedScopeChoices.value.map((choice) => choice.permission),
)

function someAreNot(shown: string[], chosen: string[]): boolean {
  return shown.some((permission) => !chosen.includes(permission))
}
function someAre(shown: string[], chosen: string[]): boolean {
  return shown.some((permission) => chosen.includes(permission))
}

const canSelectShownPermissions = computed(
  () =>
    !ordinaryPermissionsDisabled.value
    && someAreNot(filteredPermissionScopeChoices.value, props.modelValue.chosenPermissions),
)
const canUnselectShownPermissions = computed(
  () =>
    !ordinaryPermissionsDisabled.value
    && someAre(filteredPermissionScopeChoices.value, props.modelValue.chosenPermissions),
)
const canSelectShownPrivilegedPermissions = computed(
  () =>
    !props.disabled
    && someAreNot(shownPrivilegedPermissions.value, props.modelValue.chosenPrivilegedPermissions),
)
const canUnselectShownPrivilegedPermissions = computed(
  () =>
    !props.disabled
    && someAre(shownPrivilegedPermissions.value, props.modelValue.chosenPrivilegedPermissions),
)

/** `chosen` with every shown permission added, in the order they were ticked. */
function withShown(chosen: string[], shown: string[]): string[] {
  return [...chosen, ...shown.filter((permission) => !chosen.includes(permission))]
}
function withoutShown(chosen: string[], shown: string[]): string[] {
  return chosen.filter((permission) => !shown.includes(permission))
}

function selectAllShownPermissions(): void {
  emit('update:modelValue', {
    ...props.modelValue,
    choice: choiceAfterATick(),
    chosenPermissions: withShown(
      props.modelValue.chosenPermissions,
      filteredPermissionScopeChoices.value,
    ),
  })
}

function unselectAllShownPermissions(): void {
  emit('update:modelValue', {
    ...props.modelValue,
    choice: choiceAfterATick(),
    chosenPermissions: withoutShown(
      props.modelValue.chosenPermissions,
      filteredPermissionScopeChoices.value,
    ),
  })
}

function selectAllShownPrivilegedPermissions(): void {
  emit('update:modelValue', {
    ...props.modelValue,
    choice: choiceAfterATick(),
    chosenPrivilegedPermissions: withShown(
      props.modelValue.chosenPrivilegedPermissions,
      shownPrivilegedPermissions.value,
    ),
  })
}

function unselectAllShownPrivilegedPermissions(): void {
  emit('update:modelValue', {
    ...props.modelValue,
    choice: choiceAfterATick(),
    chosenPrivilegedPermissions: withoutShown(
      props.modelValue.chosenPrivilegedPermissions,
      shownPrivilegedPermissions.value,
    ),
  })
}

function chooseAllOfAccount(): void {
  emit('update:modelValue', { ...props.modelValue, choice: 'all-of-account' })
}

function chooseChosen(): void {
  emit('update:modelValue', { ...props.modelValue, choice: 'chosen' })
}

/** Tick exactly the permissions the control plane names as read only. */
function chooseReadOnly(): void {
  if (props.choices === null) return
  emit('update:modelValue', {
    choice: 'read-only',
    chosenPermissions: [...props.choices.read_only_scope_choices],
    chosenPrivilegedPermissions: [],
  })
}

function withOrWithout(permissions: string[], permission: string, ticked: boolean): string[] {
  const others = permissions.filter((each) => each !== permission)
  return ticked ? [...others, permission] : others
}

/** The choice after a tick changed: "read only" no longer names the ticks. */
function choiceAfterATick(): ControlPlaneApiKeyScopeSelection['choice'] {
  return props.modelValue.choice === 'read-only' ? 'chosen' : props.modelValue.choice
}

function togglePermission(permission: string, event: Event): void {
  emit('update:modelValue', {
    ...props.modelValue,
    choice: choiceAfterATick(),
    chosenPermissions: withOrWithout(
      props.modelValue.chosenPermissions,
      permission,
      (event.target as HTMLInputElement).checked,
    ),
  })
}

function togglePrivilegedPermission(permission: string, event: Event): void {
  emit('update:modelValue', {
    ...props.modelValue,
    choice: choiceAfterATick(),
    chosenPrivilegedPermissions: withOrWithout(
      props.modelValue.chosenPrivilegedPermissions,
      permission,
      (event.target as HTMLInputElement).checked,
    ),
  })
}
</script>
