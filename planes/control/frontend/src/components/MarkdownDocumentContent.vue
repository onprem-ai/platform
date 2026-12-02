<template>
  <div
    class="markdown-document prose prose-sm dark:prose-invert max-w-none"
    v-html="html"
  />
</template>

<script setup lang="ts">
defineProps<{
  html: string
}>()
</script>

<style>
.markdown-document h1 { font-size: 1.5em; font-weight: 700; margin: 0 0 0.75em; }
.markdown-document h2 { font-size: 1.25em; font-weight: 600; margin: 1.25em 0 0.5em; border-bottom: 1px solid hsl(var(--border)); padding-bottom: 0.3em; }
.markdown-document h3 { font-size: 1.1em; font-weight: 600; margin: 1em 0 0.4em; }
.markdown-document p { margin: 0.5em 0; line-height: 1.6; }
.markdown-document ul, .markdown-document ol { margin: 0.5em 0; padding-left: 1.5em; }
.markdown-document li { margin: 0.25em 0; }
.markdown-document code { font-size: 0.85em; background: hsl(var(--muted)); padding: 0.15em 0.4em; border-radius: 0.25em; }
.markdown-document pre { background: hsl(var(--muted)); padding: 0.75em 1em; border-radius: 0.375em; overflow-x: auto; margin: 0.75em 0; }
.markdown-document pre code { background: none; padding: 0; }
.markdown-document table { border-collapse: collapse; width: 100%; margin: 0.75em 0; font-size: 0.875em; }
.markdown-document th, .markdown-document td { border: 1px solid hsl(var(--border)); padding: 0.4em 0.75em; text-align: left; }
.markdown-document th { background: hsl(var(--muted)); font-weight: 600; }
.markdown-document strong { font-weight: 600; }
.markdown-document blockquote { border-left: 3px solid hsl(var(--border)); padding-left: 1em; margin: 0.75em 0; color: hsl(var(--muted-foreground)); }
.markdown-document hr { border: none; border-top: 1px solid hsl(var(--border)); margin: 1.5em 0; }
.markdown-document a { color: hsl(var(--primary)); text-decoration: underline; }
</style>
