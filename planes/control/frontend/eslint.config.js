import js from '@eslint/js'
import tseslint from 'typescript-eslint'
import pluginVue from 'eslint-plugin-vue'

// The panel's own rule, stated in the types and the detection contract and
// enforced here: UI strings never contain em dashes (U+2014). An em dash is
// a typographic choice that renders inconsistently across fonts and surfaces,
// and every sentence that leans on one can be rewritten with a comma, a
// colon, parentheses, or a second sentence. The rule checks what renders:
// string literals, template literals, and Vue template text. Comments are
// the house style's own territory and are not checked.
const noEmDashes = {
  meta: {
    type: 'problem',
    docs: {
      description: 'UI strings never contain em dashes (U+2014)',
    },
    schema: [],
    messages: {
      emDash:
        'Em dash (U+2014) in {{kind}}: UI strings never contain em dashes. Rewrite with a comma, a colon, parentheses, or a separate sentence.',
    },
  },
  create(context) {
    const EM_DASH = /\u2014/
    function report(node, kind) {
      context.report({ node, messageId: 'emDash', data: { kind } })
    }
    const scriptVisitor = {
      Literal(node) {
        if (typeof node.value === 'string' && EM_DASH.test(node.value)) {
          report(node, 'a string literal')
        }
      },
      TemplateElement(node) {
        const cooked = node.value.cooked
        if (typeof cooked === 'string' && EM_DASH.test(cooked)) {
          report(node, 'a template literal')
        }
      },
    }
    const templateVisitor = {
      ...scriptVisitor,
      VText(node) {
        if (EM_DASH.test(node.value)) {
          report(node, 'template text')
        }
      },
    }
    // vue-eslint-parser hands rules a helper that merges the script visitor
    // with a template-body visitor; ESLint 9 keeps it on the source code's
    // parser services, older setups on the context's. Without it (.ts and
    // .js files), the script visitor is the whole rule.
    const services =
      (context.sourceCode && context.sourceCode.parserServices) || context.parserServices
    if (services && typeof services.defineTemplateBodyVisitor === 'function') {
      return services.defineTemplateBodyVisitor(templateVisitor, scriptVisitor)
    }
    return scriptVisitor
  },
}

const onprem = { rules: { 'no-em-dashes': noEmDashes } }

export default tseslint.config(
  js.configs.recommended,
  ...tseslint.configs.recommended,
  ...pluginVue.configs['flat/recommended'],
  js.configs.recommended,
  ...tseslint.configs.recommended,
  ...pluginVue.configs['flat/recommended'],
  {
    languageOptions: {
      globals: {
        // Browser globals
        console: 'readonly',
        document: 'readonly',
        window: 'readonly',
        localStorage: 'readonly',
        sessionStorage: 'readonly',
        setTimeout: 'readonly',
        clearTimeout: 'readonly',
        setInterval: 'readonly',
        clearInterval: 'readonly',
        fetch: 'readonly',
        URL: 'readonly',
        URLSearchParams: 'readonly',
        FormData: 'readonly',
        Blob: 'readonly',
        File: 'readonly',
        FileReader: 'readonly',
        AbortController: 'readonly',
        Request: 'readonly',
        Response: 'readonly',
        Headers: 'readonly',
        Event: 'readonly',
        CustomEvent: 'readonly',
        MouseEvent: 'readonly',
        KeyboardEvent: 'readonly',
        HTMLElement: 'readonly',
        HTMLCanvasElement: 'readonly',
        HTMLInputElement: 'readonly',
        HTMLDivElement: 'readonly',
        HTMLTextAreaElement: 'readonly',
        HTMLButtonElement: 'readonly',
        HTMLFormElement: 'readonly',
        HTMLAnchorElement: 'readonly',
        HTMLImageElement: 'readonly',
        HTMLSelectElement: 'readonly',
        HTMLOptionElement: 'readonly',
        EventListener: 'readonly',
        EventSource: 'readonly',
        CanvasRenderingContext2D: 'readonly',
        Element: 'readonly',
        Node: 'readonly',
        NodeList: 'readonly',
        MutationObserver: 'readonly',
        ResizeObserver: 'readonly',
        IntersectionObserver: 'readonly',
        WebSocket: 'readonly',
        navigator: 'readonly',
        location: 'readonly',
        history: 'readonly',
        requestAnimationFrame: 'readonly',
        cancelAnimationFrame: 'readonly',
        alert: 'readonly',
        confirm: 'readonly',
        prompt: 'readonly',
        TextDecoder: 'readonly',
        TextEncoder: 'readonly',
        ReadableStream: 'readonly',
        ReadableStreamDefaultReader: 'readonly',
        WritableStream: 'readonly',
        MessageEvent: 'readonly',
        CloseEvent: 'readonly',
        ErrorEvent: 'readonly',
        ProgressEvent: 'readonly',
        Clipboard: 'readonly',
        ClipboardEvent: 'readonly',
        DOMParser: 'readonly',
        XMLSerializer: 'readonly',
        Image: 'readonly',
        Audio: 'readonly',
        PointerEvent: 'readonly',
        TouchEvent: 'readonly',
        FocusEvent: 'readonly',
        DragEvent: 'readonly',
        InputEvent: 'readonly',
        WheelEvent: 'readonly',
        TransitionEvent: 'readonly',
        AnimationEvent: 'readonly',
        getComputedStyle: 'readonly',
        matchMedia: 'readonly',
        atob: 'readonly',
        btoa: 'readonly',
        structuredClone: 'readonly',
        queueMicrotask: 'readonly',
        performance: 'readonly',
        crypto: 'readonly',
      },
    },
  },
  {
    files: ['**/*.vue'],
    languageOptions: {
      parserOptions: {
        parser: tseslint.parser,
      },
    },
  },
  {
    plugins: { onprem },
    rules: {
      'onprem/no-em-dashes': 'error',
      // Vue rules - disable formatting rules (use Prettier instead)
      'vue/multi-word-component-names': 'off',
      'vue/no-v-html': 'off',
      'vue/require-default-prop': 'off',
      'vue/max-attributes-per-line': 'off',
      'vue/singleline-html-element-content-newline': 'off',
      'vue/html-indent': 'off',
      'vue/html-closing-bracket-newline': 'off',
      'vue/first-attribute-linebreak': 'off',
      'vue/multiline-html-element-content-newline': 'off',
      'vue/attributes-order': 'off',
      'vue/attribute-hyphenation': 'off',
      'vue/html-self-closing': 'off',

      // TypeScript rules
      '@typescript-eslint/no-unused-vars': ['error', {
        argsIgnorePattern: '^_',
        varsIgnorePattern: '^(props|emit)$',  // Vue defineProps/defineEmits pattern
        ignoreRestSiblings: true,  // allow const { unwanted, ...rest } = obj
      }],
      '@typescript-eslint/no-explicit-any': 'warn',

      // General
      'no-console': ['warn', { allow: ['warn', 'error'] }],

      // Secure-context-only browser APIs. Operators reach the control plane by a
      // LAN address over plain http, where these do not exist: crypto.randomUUID
      // once took the whole Models page down there. The test environment has them
      // all, so no test can catch it; this rule does. Ids come from the control
      // plane, and the clipboard goes through utils/clipboard.ts, which falls
      // back on an insecure origin.
      'no-restricted-properties': ['error',
        { object: 'crypto', property: 'randomUUID', message: 'crypto.randomUUID exists only in a secure context (https or localhost); operators on a plain-http LAN address have none. Have the control plane mint the id.' },
        { object: 'crypto', property: 'subtle', message: 'crypto.subtle exists only in a secure context (https or localhost); do the cryptography in the control plane.' },
        { object: 'navigator', property: 'clipboard', message: 'navigator.clipboard exists only in a secure context (https or localhost); use copyToClipboard from @/utils/clipboard, which falls back on a plain-http origin.' },
        { object: 'window', property: 'isSecureContext', message: 'Do not branch on the secure context; use an API that works on a plain-http origin.' },
      ],
    },
  },
  {
    // The sanctioned uses: the copy helper tries the async clipboard API first and
    // falls back when it is missing or refuses, and tests stub or remove these APIs
    // to run the page the way a plain-http origin sees it.
    files: ['src/utils/clipboard.ts', 'src/**/*.test.ts', 'src/testing/**'],
    rules: { 'no-restricted-properties': 'off' },
  },
  {
    files: ['*.config.js', '*.config.ts', 'vite.config.*'],
    languageOptions: {
      globals: {
        process: 'readonly',
        __dirname: 'readonly',
        __filename: 'readonly',
        module: 'readonly',
        require: 'readonly',
        exports: 'readonly',
      },
    },
  },
  {
    ignores: ['dist/**', 'node_modules/**', '**/node_modules/**'],
  }
)
