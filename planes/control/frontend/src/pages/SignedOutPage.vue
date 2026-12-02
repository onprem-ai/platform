<template>
  <div class="flex h-full w-full items-center justify-center">
    <div class="flex w-full max-w-sm flex-col gap-4 rounded-lg bg-background/90 p-8 text-center">
      <h1 class="text-2xl font-semibold tracking-tight">You are signed out</h1>
      <p class="text-sm text-muted-foreground">
        Your session of the onprem.ai control plane ended.
      </p>
      <Button size="lg" data-testid="sign-in-again" @click="signInAgain">Sign in again</Button>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * Where sign-out ends: the control plane's session is over, and, when the identity
 * provider offers it, the provider's too (it sends the browser back here). This page
 * never redirects by itself; in single-sign-on-only mode, going to the login page
 * would sign the person straight back in, so that happens only when they ask.
 */
import { Button } from '@/components/ui/button'

function signInAgain() {
  globalThis.location.assign('/login')
}
</script>
