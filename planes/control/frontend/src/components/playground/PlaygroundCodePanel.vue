<template>
  <div class="space-y-2">
    <div class="flex items-center justify-between">
      <h3 class="text-sm font-semibold text-muted-foreground">Code for this request</h3>
      <!-- Deep link into the in-app API reference docs group -->
      <RouterLink
        :to="documentationPageLocation(API_DOC_SLUG)"
        class="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground hover:underline"
      >
        <BookOpen class="h-3.5 w-3.5" />
        API reference
      </RouterLink>
    </div>

    <div
      v-if="gatewayBaseUrlMissing"
      class="rounded-md border border-destructive/50 bg-destructive/10 p-2 text-xs text-destructive"
    >
      Select a gateway endpoint before copying a request example.
    </div>

    <Tabs default-value="curl" class="w-full">
      <TabsList class="grid w-full grid-cols-3">
        <TabsTrigger value="curl">curl</TabsTrigger>
        <TabsTrigger value="python">Python</TabsTrigger>
        <TabsTrigger value="javascript">JavaScript</TabsTrigger>
      </TabsList>

      <TabsContent
        v-for="language in SNIPPET_LANGUAGES"
        :key="language"
        :value="language"
        class="space-y-2 mt-3"
      >
        <div class="flex items-center justify-between">
          <span class="text-xs text-muted-foreground">OpenAI-compatible, via the AI Gateway</span>
          <!-- Copying with a real key is a deliberate act (dropdown), never the default -->
          <CopyWithKeyDropdown @copy="(key) => copySnippet(language, key)" />
        </div>
        <CodeBlock :value="snippetFor(language)" />
      </TabsContent>
    </Tabs>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { RouterLink } from 'vue-router'
import { BookOpen } from 'lucide-vue-next'
import { documentationPageLocation } from '@/composables/useDocumentation'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import CodeBlock from '@/components/CodeBlock.vue'
import CopyWithKeyDropdown from '@/components/CopyWithKeyDropdown.vue'
import { copyToClipboard } from '@/utils/clipboard'

const props = defineProps<{
  modelId: string
  systemPrompt: string
  /** The single-shot prompt of the lab form (the whole user side of the request). */
  promptText: string
  maxTokens?: number
  temperature?: number
  /** The Stream switch's choice; the examples promise what the panel actually runs. */
  stream?: boolean
  gatewayBaseUrl: string | null
}>()

const SNIPPET_LANGUAGES = ['curl', 'python', 'javascript'] as const
type SnippetLanguage = (typeof SNIPPET_LANGUAGES)[number]

// The documentation page of the request this panel shows ('<group>/<file>', see
// documentationPageLocation).
const API_DOC_SLUG = 'guides/inference-api/chat-completions'

const gatewayBaseUrlMissing = computed(() => props.gatewayBaseUrl === null)
const gatewayBaseUrl = computed(() =>
  props.gatewayBaseUrl?.replace(/\/$/, '') ?? 'https://<GATEWAY_URL>',
)

interface SnippetMessage {
  role: 'system' | 'user'
  content: string
}

// The CURRENT request: system prompt + the single-shot user prompt.
const snippetMessages = computed<SnippetMessage[]>(() => {
  const messages: SnippetMessage[] = []
  if (props.systemPrompt.trim() !== '') {
    messages.push({ role: 'system', content: props.systemPrompt })
  }
  messages.push({ role: 'user', content: props.promptText || 'Hello!' })
  return messages
})

/** "max_tokens"/"temperature" lines only when the operator set them. */
function optionalParamEntries(): [string, number][] {
  const entries: [string, number][] = []
  if (props.maxTokens !== undefined) entries.push(['max_tokens', props.maxTokens])
  if (props.temperature !== undefined) entries.push(['temperature', props.temperature])
  return entries
}

function buildCurlSnippet(apiKey?: string): string {
  const keyValue = apiKey || '<YOUR_API_KEY>'
  const bodyLines = [
    `  "model": ${JSON.stringify(props.modelId)},`,
    ...optionalParamEntries().map(([name, value]) => `  "${name}": ${value},`),
    '  "messages": [',
    snippetMessages.value
      .map((message) => `    {"role": "${message.role}", "content": ${JSON.stringify(message.content)}}`)
      .join(',\n'),
    '  ],',
    `  "stream": ${props.stream ?? true}`,
  ]
  return `curl ${gatewayBaseUrl.value}/openai/v1/chat/completions \\
  -H "Authorization: Bearer ${keyValue}" \\
  -H "Content-Type: application/json" \\
  -d '{
${bodyLines.join('\n')}
}'`
}

function buildPythonSnippet(apiKey?: string): string {
  const keyValue = apiKey || '<YOUR_API_KEY>'
  const messageLines = snippetMessages.value
    .map((message) => `        {"role": "${message.role}", "content": ${JSON.stringify(message.content)}},`)
    .join('\n')
  const paramLines = optionalParamEntries()
    .map(([name, value]) => `    ${name}=${value},`)
    .join('\n')
  return `from openai import OpenAI

client = OpenAI(
    base_url="${gatewayBaseUrl.value}/openai/v1",
    api_key="${keyValue}",
)

stream = client.chat.completions.create(
    model=${JSON.stringify(props.modelId)},
    messages=[
${messageLines}
    ],
${paramLines ? paramLines + '\n' : ''}    stream=${(props.stream ?? true) ? 'True' : 'False'},
)
for chunk in stream:
    if chunk.choices and chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="", flush=True)`
}

function buildJavascriptSnippet(apiKey?: string): string {
  const keyValue = apiKey || '<YOUR_API_KEY>'
  const messageLines = snippetMessages.value
    .map((message) => `    { role: '${message.role}', content: ${JSON.stringify(message.content)} },`)
    .join('\n')
  const paramLines = optionalParamEntries()
    .map(([name, value]) => `  ${name}: ${value},`)
    .join('\n')
  return `import OpenAI from 'openai';

const client = new OpenAI({
  baseURL: '${gatewayBaseUrl.value}/openai/v1',
  apiKey: '${keyValue}',
});

const stream = await client.chat.completions.create({
  model: ${JSON.stringify(props.modelId)},
  messages: [
${messageLines}
  ],
${paramLines ? paramLines + '\n' : ''}  stream: ${props.stream ?? true},
});
for await (const chunk of stream) {
  process.stdout.write(chunk.choices[0]?.delta?.content ?? '');
}`
}

const snippetBuilders: Record<SnippetLanguage, (apiKey?: string) => string> = {
  curl: buildCurlSnippet,
  python: buildPythonSnippet,
  javascript: buildJavascriptSnippet,
}

function snippetFor(language: SnippetLanguage): string {
  return snippetBuilders[language]()
}

function copySnippet(language: SnippetLanguage, apiKey?: string): void {
  void copyToClipboard(snippetBuilders[language](apiKey))
}
</script>
