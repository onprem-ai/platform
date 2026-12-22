<template>
  <div class="mx-auto flex w-full max-w-2xl flex-col gap-4">
    <header class="flex items-center gap-2">
      <KeyRound class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Grant Access to AI Agent</h1>
    </header>
    <!-- Until the access is allowed: the warning, the notices and the form. Once it is
         allowed, the result below takes their place: the person has one thing left to
         do, and nothing else is drawn beside it. -->
    <template v-if="allowed === null">
    <!-- The one sentence that stops a person from confirming a stranger's link: a
         heavy border, bold text and an icon, so it does not rely on color. -->
    <p
      class="flex items-start gap-2 rounded-md border-2 border-foreground p-3 text-sm font-semibold"
      role="note"
      data-testid="agent-access-own-agent-warning"
    >
      <TriangleAlert class="mt-0.5 h-5 w-5 shrink-0" aria-hidden="true" />
      Only continue if your own AI agent sent you this link.
    </p>

    <!-- A link opened by hand, or cut by a chat program: its own state. The form
         below stays drawn, disabled. -->
    <p
      v-if="link === null"
      class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm"
      role="alert"
      data-testid="agent-access-link-incomplete"
    >
      This link is incomplete: it does not hold everything your AI agent put into it, so
      no access can be allowed with it. Copy the instructions again under
      <RouterLink class="underline underline-offset-2" :to="{ name: RouteNames.McpAccess }">Settings → MCP access</RouterLink>
      and give them to your AI agent; it answers with a new link.
    </p>

    <ApiFailureMessage
      v-if="loadError !== null"
      :failure="loadError"
      role="alert"
      data-testid="agent-access-load-error"
      class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    />

    <form class="surface flex flex-col gap-4 p-4" data-testid="agent-access-form" @submit.prevent="allowAccess">
      <div class="flex flex-col gap-1 text-sm">
        <span class="flex items-center gap-1">
          <Label for="agent-access-name">Access name:</Label>
          <InfoHint :text="nameExplanation" label="About Access name" data-testid="agent-access-name-info" />
        </span>
        <Input
          id="agent-access-name"
          v-model="name"
          class="font-mono"
          required
          autocomplete="off"
          spellcheck="false"
          data-testid="agent-access-name"
          :disabled="formDisabledReason !== null"
        />
      </div>

      <!-- "Allowed IPs": the address the control plane saw this browser come from,
           never a value from the link. Not drawn as a field before the control plane
           answered: an empty field would say "any address". -->
      <div class="flex flex-col gap-1 text-sm" data-testid="agent-access-works-from">
        <template v-if="facts === null">
          <span class="font-medium leading-none">Allowed IPs:</span>
          <span v-if="factsState === 'loading'" data-testid="agent-access-works-from-loading">
            <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
          </span>
          <span v-else class="text-muted-foreground" :title="NOT_ANSWERED_REASON">N/A</span>
        </template>
        <AllowedSourceRangesField
          v-else
          v-model="worksFrom"
          :request-source-address="facts.request_source_address"
          :request-source-address-answered="true"
          :additional-explanation="withoutLimitExplanation"
          :disabled="formDisabledReason !== null"
        />
      </div>

      <div class="flex flex-col gap-1 text-sm">
        <span class="flex items-center gap-1">
          <Label for="agent-access-lifetime">Expires in:</Label>
          <InfoHint :text="LIFETIME_EXPLANATION" label="About Expires in" data-testid="agent-access-lifetime-info" />
        </span>
        <span v-if="factsState === 'loading'" data-testid="agent-access-lifetime-loading">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
        </span>
        <span v-else-if="facts === null" class="text-muted-foreground" :title="NOT_ANSWERED_REASON">N/A</span>
        <select
          v-else
          id="agent-access-lifetime"
          v-model="lifetimeHours"
          required
          class="h-9 w-full rounded-md border border-input bg-background px-2 text-sm disabled:cursor-not-allowed disabled:opacity-50"
          data-testid="agent-access-lifetime"
          :disabled="formDisabledReason !== null"
        >
          <option
            v-for="hours in facts.agent_access_lifetime_hour_choices"
            :key="hours"
            :value="hours"
          >{{ lifetimeLabel(hours) }}</option>
        </select>
      </div>

      <ControlPlaneApiKeyScopePicker
        v-model="scopeSelection"
        :choices="scopeChoices"
        :choices-failed="factsState === 'failed'"
        :disabled="formDisabledReason !== null"
      />

      <!-- The confirmation of identity, drawn only once the control plane asked for
           it: it refuses "Allow access" and names the password as the confirmation
           (`CONFIRM_IDENTITY_HEADER`). Its sentence is the field's reason. The page
           decides nothing about when a password is needed. -->
      <div v-if="passwordAsked" class="flex flex-col gap-1 text-sm" data-testid="agent-access-password-field">
        <Label for="agent-access-password">Your password</Label>
        <Input
          id="agent-access-password"
          v-model="password"
          type="password"
          autocomplete="current-password"
          data-testid="agent-access-password"
          :aria-describedby="passwordRefusal === null ? undefined : 'agent-access-password-reason'"
          :disabled="formDisabledReason !== null"
        />
        <ApiFailureMessage
          v-if="passwordRefusal !== null"
          id="agent-access-password-reason"
          :failure="passwordRefusal"
          role="alert"
          data-testid="agent-access-password-reason"
          class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
        />
      </div>

      <ApiFailureMessage
        v-if="refusal !== null"
        :failure="refusal"
        role="alert"
        data-testid="agent-access-refusal"
        class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
      />

      <div class="flex items-center gap-2">
        <Button
          type="submit"
          data-testid="agent-access-allow"
          :disabled="pending || factsState === 'loading' || formDisabledReason !== null"
        >
          <Loader2 v-if="pending || factsState === 'loading'" class="animate-spin" aria-label="Loading" />
          Allow access
        </Button>
        <InfoHint
          v-if="formDisabledReason !== null"
          :text="formDisabledReason"
          data-testid="agent-access-allow-unavailable"
        />
      </div>
    </form>
    </template>

    <!-- The access is allowed, and the setup is not finished: the agent needs the
         code. The headline is the one instruction, and it takes the focus, so a
         screen reader reads it. -->
    <template v-else>
      <RouterLink
        class="inline-flex items-center gap-1 self-start text-sm underline underline-offset-2"
        :to="{ name: RouteNames.McpAccess }"
        data-testid="agent-access-back-link"
      >
        <ArrowLeft class="h-4 w-4" aria-hidden="true" />
        Back to MCP access
      </RouterLink>
      <section
        class="flex flex-col gap-3 rounded-md border-2 border-foreground p-4 text-sm"
        aria-labelledby="agent-access-allowed-headline"
        data-testid="agent-access-allowed"
      >
        <h2
          id="agent-access-allowed-headline"
          ref="allowedHeadline"
          tabindex="-1"
          class="text-lg font-semibold outline-none"
          data-testid="agent-access-allowed-headline"
        >Copy this code and paste it to your AI agent to finish the setup.</h2>
        <div class="flex items-center gap-3">
          <!-- Grouped for reading only; named for a screen reader, one character at
               a time. -->
          <code
            role="img"
            class="select-all font-mono text-4xl font-semibold tracking-[0.2em]"
            :aria-label="`Code for your AI agent: ${allowed.code.split('').join(' ')}`"
            data-testid="agent-access-code"
          >{{ groupedCode }}</code>
          <CopyButton :value="groupedCode" label="the code" data-testid="agent-access-code-copy" />
        </div>
        <p class="flex items-center gap-1" data-testid="agent-access-code-once">
          The code is shown only now.
          <InfoHint
            :text="CODE_LOST_EXPLANATION"
            label="About a lost code"
            data-testid="agent-access-code-once-info"
          />
        </p>
        <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
          <dt class="text-muted-foreground">Name:</dt>
          <dd class="font-mono" data-testid="agent-access-allowed-name">{{ allowed.key.name }}</dd>
          <dt class="text-muted-foreground">Works until:</dt>
          <dd data-testid="agent-access-allowed-until">{{ allowed.key.expires_at === null ? 'never' : formatTimestampWithTimeZone(allowed.key.expires_at) }}</dd>
          <dt class="text-muted-foreground">Allowed IPs:</dt>
          <dd class="font-mono" data-testid="agent-access-allowed-from">{{ allowed.key.allowed_source_ranges === null ? 'any address' : allowed.key.allowed_source_ranges.join(', ') }}</dd>
        </dl>
      </section>
    </template>
  </div>
</template>

<script setup lang="ts">
/**
 * The agent access confirm page: the signed-in person allows their own AI agent access
 * to the control plane, without a key ever being copied.
 *
 * The agent's link is `/mcp-access/confirm#agent-key-half-digest=<64 hex>&ticket=<ticket>&name=<name>`.
 * The three values are in the fragment on purpose: a browser never sends a fragment,
 * so no server logs them. The page reads them from the route's hash, or after a
 * sign-in from the fragment `utils/authRedirect.ts` kept in the browser, and checks
 * nothing about them: the control plane validates the request and its refusal is shown as it
 * answers it.
 *
 * Opening the page changes nothing: it reads the key list for the facts the form shows
 * (the person's own address, the lifetimes, the permissions, the name rule). "Allow
 * access" sends the create command with the link's digest and ticket; the control
 * plane answers the second half of the two-part key, the code, which is shown this one
 * time and lives only in this page's state. Once the access is allowed, the form is
 * gone and the page shows the result alone: the instruction to paste the code to the
 * agent, the code, and the facts of the access.
 *
 * The page asks for no password at first. When the control plane refuses and its
 * answer's `X-Onprem-Ai-Confirm-Identity` header says `password`, the page draws the
 * password field with the refusal's sentence, and the next "Allow access" sends it.
 * Every other refusal, the one for a single sign-on account that must sign in again
 * included, is shown as the control plane answers it.
 */
import { computed, nextTick, onMounted, ref } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { ArrowLeft, KeyRound, Loader2, TriangleAlert } from 'lucide-vue-next'

import AllowedSourceRangesField from '@/components/AllowedSourceRangesField.vue'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import ControlPlaneApiKeyScopePicker from '@/components/ControlPlaneApiKeyScopePicker.vue'
import CopyButton from '@/components/CopyButton.vue'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { RouteNames } from '@/router/route-names'
import { takeKeptFragment } from '@/utils/authRedirect'
import {
  createControlPlaneApiKey,
  listControlPlaneApiKeys,
  type ControlPlaneApiKeyList,
  type CreatedControlPlaneApiKey,
} from '@/utils/controlPlaneApiKeyCommands'
import {
  sameAsUserScopeSelection,
  allowedSourceRangesOfText,
  scopesOfSelection,
  type ControlPlaneApiKeyScopeChoices,
  type ControlPlaneApiKeyScopeSelection,
} from '@/utils/controlPlaneApiKeyForm'
import { apiFailureOf, localFailure, responseHeaderOf, type ApiFailure } from '@/utils/error'

defineOptions({ name: 'AgentAccessConfirmPage' })

/** Behind the absence marker of a fact the key list did not answer. */
const NOT_ANSWERED_REASON = 'The control plane did not answer this; see the message above.'

/** What the info icons of the form and of the code open. */
const NAME_LISTED = 'The access is listed under this name.'
const LIFETIME_EXPLANATION =
  'The access ends by itself after this time. You can revoke it earlier under Settings → MCP access.'
const CODE_LOST_EXPLANATION =
  'Give the code only to your own AI agent, and never enter it on a web page. If you leave '
  + 'or reload this page before your AI agent has the code, the code is lost: revoke the '
  + 'access under Settings → MCP access, copy the instructions again, and give them to '
  + 'your agent.'

/** The response header of a refusal that asks the signed-in person to confirm that it
 * is them (`auth.confirm_own_identity` on the control plane), and its value when the
 * confirmation is the account's password. */
const CONFIRM_IDENTITY_HEADER = 'X-Onprem-Ai-Confirm-Identity'
const CONFIRM_IDENTITY_BY_PASSWORD = 'password'

const route = useRoute()
const router = useRouter()

/** The three values of the agent's link, from the address's fragment; null when one
 * is missing. */
interface AgentAccessLink {
  agentKeyHalfDigest: string
  ticket: string
  name: string
}

function agentAccessLinkOf(hash: string): AgentAccessLink | null {
  const values = new URLSearchParams(hash.startsWith('#') ? hash.slice(1) : hash)
  const agentKeyHalfDigest = values.get('agent-key-half-digest') ?? ''
  const ticket = values.get('ticket') ?? ''
  const name = values.get('name') ?? ''
  if (agentKeyHalfDigest === '' || ticket === '' || name === '') return null
  return { agentKeyHalfDigest, ticket, name }
}

/** The fragment kept in the browser while the person signed in: the sign-in's
 * redirect carries no fragment, so the page comes back without one. Taken once. */
const keptFragment = route.hash === '' ? takeKeptFragment(route.fullPath) : null
const link = computed(() => agentAccessLinkOf(route.hash !== '' ? route.hash : keptFragment ?? ''))
if (keptFragment !== null) {
  // Back into the address: a reload still has the values, and the address is the one
  // source from here on. The same page stays mounted, and the guard lets a signed-in
  // browser through, so this is one navigation and no loop.
  void router.replace({ path: route.path, query: route.query, hash: keptFragment })
}

/** The key list's answer: the facts the form shows. null until it answered. */
const facts = ref<ControlPlaneApiKeyList | null>(null)
const loadError = ref<ApiFailure | null>(null)
const factsState = computed<'loading' | 'failed' | 'answered'>(() => {
  if (facts.value !== null) return 'answered'
  return loadError.value === null ? 'loading' : 'failed'
})
const scopeChoices = computed<ControlPlaneApiKeyScopeChoices | null>(() =>
  facts.value === null
    ? null
    : {
        permission_scope_choices: facts.value.permission_scope_choices,
        privileged_scope_choices: facts.value.privileged_scope_choices,
        read_only_scope_choices: facts.value.read_only_scope_choices,
      },
)

/** The name rule is the control plane's; the icon is drawn before it answered, and
 * its text then holds only what the page itself knows. */
const nameExplanation = computed(() => {
  const nameRule = facts.value?.name_rule ?? null
  return nameRule === null ? NAME_LISTED : `${nameRule} ${NAME_LISTED}`
})
/** The longest lifetime of an access without an address limit, for the "Allowed IPs"
 * explanation; the number is the control plane's. */
const withoutLimitExplanation = computed(() => {
  const hours = facts.value?.agent_access_lifetime_hours_without_address_limit ?? null
  return hours === null ? '' : `Without a limit, the access can last at most ${lifetimeLabel(hours)}.`
})

const name = ref(link.value?.name ?? '')
/** The "Allowed IPs" field's text; filled with the person's own address once the
 * control plane answered it. */
const worksFrom = ref('')
const lifetimeHours = ref<number | null>(null)
/** The page starts with the account's own scope. Its privileged permissions are the
 * control plane's answer, filled in when the list answered; "Allow access" waits for
 * that answer, so the choice is never sent without them. */
const scopeSelection = ref<ControlPlaneApiKeyScopeSelection>(sameAsUserScopeSelection(null))
/** True once the control plane refused "Allow access" and asked for the password: the
 * field is drawn from then on. */
const passwordAsked = ref(false)
const password = ref('')
/** The control plane's sentence of the refusal that asks for the password. */
const passwordRefusal = ref<ApiFailure | null>(null)

const pending = ref(false)
const refusal = ref<ApiFailure | null>(null)
/** The access the control plane allowed, with the code: only in this page's state. */
const allowed = ref<{ key: CreatedControlPlaneApiKey; code: string } | null>(null)
/** The result's headline, which takes the focus when the result replaces the form. */
const allowedHeadline = ref<HTMLElement | null>(null)
/** The code as a person reads and copies it: its 8 characters in two groups of four
 * with a hyphen (the agent's instructions take the hyphen out). A value of another
 * length is shown as the control plane answered it. */
const groupedCode = computed(() => {
  const code = allowed.value?.code ?? ''
  return code.length === 8 ? `${code.slice(0, 4)}-${code.slice(4)}` : code
})

/** Why the form cannot be used, in the person's words; null when it can. */
const formDisabledReason = computed<string | null>(() => {
  if (link.value === null) {
    return 'This link is incomplete. Copy the instructions again under Settings → MCP access and give them to your AI agent; it answers with a new link.'
  }
  if (factsState.value === 'failed') {
    return 'The control plane did not answer what this page needs; see the message above. Reload the page.'
  }
  return null
})

onMounted(async () => {
  try {
    const answered = await listControlPlaneApiKeys(false)
    worksFrom.value = answered.request_source_address ?? ''
    lifetimeHours.value = answered.agent_access_default_lifetime_hours
    if (scopeSelection.value.choice === 'same-as-user') {
      scopeSelection.value = sameAsUserScopeSelection(answered)
    }
    facts.value = answered
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The control plane did not answer what this page needs')
  }
})

async function allowAccess(): Promise<void> {
  if (link.value === null || facts.value === null || lifetimeHours.value === null) return
  if (allowed.value !== null) return
  pending.value = true
  refusal.value = null
  passwordRefusal.value = null
  try {
    const created = await createControlPlaneApiKey({
      agent_key_half_digest: link.value.agentKeyHalfDigest,
      agent_access_ticket: link.value.ticket,
      name: name.value,
      scopes: scopesOfSelection(scopeSelection.value),
      lifetime_hours: lifetimeHours.value,
      allowed_source_ranges: allowedSourceRangesOfText(worksFrom.value),
      password: passwordAsked.value && password.value !== '' ? password.value : null,
    })
    if (created.key_second_half === null) {
      refusal.value = localFailure(
        `The control plane allowed the access ${created.name} but answered no code, so `
          + 'your AI agent cannot connect with it. Revoke it under Settings → MCP access '
          + 'and copy the instructions again.',
      )
      return
    }
    allowed.value = { key: created, code: created.key_second_half }
    password.value = ''
    await nextTick()
    allowedHeadline.value?.focus()
  } catch (error) {
    // The form stays as the person filled it, to correct and send again.
    const failure = apiFailureOf(error, 'The access was not allowed')
    if (responseHeaderOf(error, CONFIRM_IDENTITY_HEADER) === CONFIRM_IDENTITY_BY_PASSWORD) {
      // The control plane asks for the password (none was sent, or it was not
      // correct): draw the field, empty, with the sentence as its reason.
      passwordAsked.value = true
      password.value = ''
      passwordRefusal.value = failure
      await nextTick()
      document.getElementById('agent-access-password')?.focus()
    } else {
      refusal.value = failure
    }
  } finally {
    pending.value = false
  }
}

/** A lifetime in the unit a person reads: whole days as days, anything else as hours. */
function lifetimeLabel(hours: number): string {
  if (hours % 24 === 0) {
    const days = hours / 24
    return days === 1 ? '1 day' : `${days} days`
  }
  return hours === 1 ? '1 hour' : `${hours} hours`
}

/** A time with its time zone, so "until when" cannot be misread. */
function formatTimestampWithTimeZone(timestamp: string): string {
  return new Date(timestamp).toLocaleString(undefined, {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    timeZoneName: 'short',
  })
}
</script>
