# Apple Metal detection — research

The `apple-metal` provider (the Apple chain of
[hardware-detection.md](../../architecture/hardware-detection.md)) answers whether this Mac's built-in Apple GPU can run Metal-based
inference engines. It is a two-gate chain: gate 1 — an Apple GPU exists in this
machine; gate 2 — Metal is usable on it. Both gates read the operating system's
own hardware reporter, `system_profiler`, because a native Metal device
enumeration would need cgo against the macOS frameworks and break the node's
pure-Go cross-platform builds; the reporter's own answer is the honest pure-Go
proxy.

## The probe

```
/usr/sbin/system_profiler SPDisplaysDataType -json
```

run first; when no Metal statement can be read from that output, the provider
retries once with

```
/usr/sbin/system_profiler SPDisplaysDataType -json -detailLevel full
```

before answering "the report does not state the GPU's Metal support". The
`-detailLevel full` belt exists because mini-detail JSON is a known subset on
some macOS versions (the `systeminformation` library runs full detail for
exactly this reason, see sources); on macOS 26.4 both forms are byte-identical
for `SPDisplaysDataType`. Both outputs are stored as the detection's probe
evidence and shown in the panel's detection modal.

The text form (`system_profiler SPDisplaysDataType` without `-json`) is for
humans; the node never parses it, and the reason texts must not send an
operator to the text form to verify what the node read from the JSON form —
the modal shows the JSON the node actually read instead.

## The field inventory

The Metal support answer lives in the `SPDisplaysDataType` entries, one entry
per display adapter. Apple has spelled the field three ways across the eras,
and the values carry their own vocabulary.

### The JSON key spellings

| Spelling | Era | Confidence | Source |
|---|---|---|---|
| `spdisplays_metal` | macOS ≤ 11, Intel Macs (NVIDIA/AMD GPUs and Intel IGP) | published-source | GTX 680 Mac plist sample (Akemi gist); the `systeminformation` library reads this key first |
| `spdisplays_metalfamily` | macOS 10.15–12 (Intel Iris era, early Apple Silicon) | published-source | Intel Iris sample (sebhildebrandt/systeminformation#567); `systeminformation` reads it as the fallback |
| `spdisplays_mtlgpufamilysupport` | macOS 26+ (Tahoe) | verified-locally | this repository's M1 Pro on macOS 26.4.1 (Build 25E253) |
| `spdisplays_mtlgpufamilysupport` | macOS 13–15 (Ventura–Sequoia) | inferred | expected from the value forms seen in the wild (`spdisplays_metal3`); no raw JSON sample published yet |

The compressed `mtl` spelling in `spdisplays_mtlgpufamilysupport` is the one a
key matcher that only looks for "metal" misses — the exact failure found on
2026-09-14 on an M1 Pro running macOS 26.4: the report stated
`"spdisplays_mtlgpufamilysupport": "spdisplays_metal4"` and the detection
answered "the report does not state the GPU's Metal support".

Sibling keys exist in the reporter's own property list — `spdisplays_metal_headless`,
`spdisplays_metal_peer_group`, `spdisplays_metal_peer_index`,
`spdisplays_metal_removable`, `spdisplays_metal_slot` (sebhildebrandt/systeminformation#567
shows the full `_properties` table). None of them is the support answer;
they describe headless/peer/slot properties and carry yes/no or numeric values.

### The JSON value spellings

| Value | Meaning | Confidence | Source |
|---|---|---|---|
| `spdisplays_supported` | Metal supported (pre-versioned era) | published-source | GTX 680 Mac sample |
| `spdisplays_mtlgpufamilymac1` (and `mac2`, …) | Metal GPU family Mac 1/2 — an Intel-Mac family token; supported | published-source | Intel Iris sample |
| `spdisplays_mtlgpufamilyapple7` (and `apple8`, `apple9`, `apple10`) | Apple-Silicon family tokens (M1 = Apple 7, M2 = Apple 8, M3/M4 = Apple 9, M5 = Apple 10); supported | inferred for the exact token values from Apple's Metal Feature Set Tables; the key spelling is published | Apple Metal Feature Set Tables; M1 text rendering "Metal Family: Supported, Metal GPUFamily Apple 7" |
| `spdisplays_metal3` | Metal 3 | inferred | text rendering "Metal Support: Metal 3" is published (Studyraft, Sonoma-era samples); raw JSON sample still wanted |
| `spdisplays_metal4` | Metal 4 | verified-locally | this repository's M1 Pro on macOS 26.4.1 |
| `spdisplays_notsupported` / `spdisplays_unsupported` | Not supported | inferred | the EDR sibling fields spell negation `spdisplays_notsupported` (Akemi gist); a Metal-unsupported spelling has not been observed — pre-Metal Macs (2011 and earlier) simply do not carry the field |

Note the trap: `spdisplays_mtlgpufamilyapple7` contains neither "metal" nor
"supported" — a value matcher that only accepts those two words reports unknown
on every `metalfamily`-era Mac. The value vocabulary must include the
`mtlgpufamily` family tokens.

### The text renderings (for operator-facing reason texts; the node never parses these)

Apple's own support document (102894) defines the two renderings: "If you see
Metal Support, you will also see the latest version of Metal supported. If you
see Metal Family, your Mac supports Metal 2 and earlier." Observed forms:
`Metal: Supported` (older Intel Macs), `Metal Family: Supported, Metal GPUFamily
Apple 7` (M1, Big Sur/Monterey), `Metal Support: Metal 3` (Ventura-era),
`Metal Support: Metal 4` (Tahoe). Metal 3 arrived with macOS Ventura 13; Metal 4
with macOS Tahoe 26.

## The parser rules derived

Implemented in
`planes/inference/lifecycle-manager/internal/hardware/applemetal.go`, with one
regression fixture per inventory entry in `applemetal_test.go`:

1. **Scope**: gate 2 reads the Metal statement from the entry gate 1 identified
   as the built-in Apple GPU — not from any other adapter's entry. A Mac with an
   AMD eGPU answers from its own GPU, not the eGPU's Metal line.
2. **Key priority, then tolerance**: accept `spdisplays_metal`,
   `spdisplays_mtlgpufamilysupport`, `spdisplays_metalfamily` first (the
   published spellings, in no particular order of preference beyond exactness),
   then any key whose lowercase contains `metal` or `mtl` — a future spelling of
   either family is tolerated before it is ever seen.
3. **Value vocabulary, negation first**: a value containing `notsupported` or
   `unsupported` is a no; then a value containing `metal` (`spdisplays_metal4`,
   `Metal 4`) or `mtlgpufamily` (`spdisplays_mtlgpufamilyapple7`) or `supported`
   (`spdisplays_supported`) is a yes; anything else is unknown — the capability
   says not checked rather than guessing.
4. **Non-string values never answer**: the sibling metal keys carry numbers and
   yes/no tokens; the value vocabulary cannot match them, so they cannot
   false-positive.
5. **The detail-level belt**: plain `-json` first; when no Metal statement could
   be read, one retry with `-detailLevel full` before answering unknown. Both
   outputs are the detection's stored probe evidence.

## Fixtures

`planes/inference/lifecycle-manager/internal/hardware/applemetal_test.go`
carries one JSON fixture per inventory row: the macOS 26 `mtlgpufamilysupport`
shape (verified locally), the `spdisplays_metal: spdisplays_supported` shape,
the `metalfamily: mtlgpufamilymac1` Intel shape, the `metalfamily:
mtlgpufamilyapple7` Apple-Silicon shape, the `metal3` shape, the unsupported
shapes, the sibling-key trap shape, and the no-Apple-GPU and reporter-failure
shapes.

## Open questions

- A raw JSON sample from macOS 13–15 (Ventura–Sequoia) confirming the exact key
  for the `spdisplays_metal3` era — inferred `spdisplays_mtlgpufamilysupport`
  today; when an operator's modal evidence shows it, record it here.
- A raw JSON sample of any not-supported spelling — none published; the
  negation vocabulary (`notsupported`, `unsupported`) covers both candidates.
- Whether any macOS version omits the Metal field at mini detail while carrying
  it at full detail — the retry belt covers the case regardless.

## Sources

- Apple Support, "Support for Metal on Apple devices" (document 102894) — the
  authoritative Metal Support vs Metal Family statement and the Metal 3
  (macOS Ventura 13) / Metal 4 (macOS Tahoe 26) boundaries:
  https://support.apple.com/en-us/102894
- Apple Developer, "Metal Feature Set Tables" — the Apple GPU family tokens
  (Apple 2–10; M1 = Apple 7, M2 = Apple 8, M3/M4 = Apple 9, M5 = Apple 10):
  https://developer.apple.com/metal/Metal-Feature-Set-Tables.pdf
- sebhildebrandt/systeminformation#567 — the Intel Iris `spdisplays_metalfamily:
  spdisplays_mtlgpufamilymac1` JSON sample, the `_properties` table listing the
  sibling metal keys, and the library's use of `-detailLevel full`:
  https://github.com/sebhildebrandt/systeminformation/issues/567
- `systeminformation` v6 `src/darwin/gpu.ts` — the real-world precedent of
  multi-key tolerance (`spdisplays_metal || spdisplays_metalfamily`):
  https://github.com/sebhildebrandt/systeminformation
- Akemi's gist — the NVIDIA GTX 680 Mac plist sample carrying
  `spdisplays_metal = spdisplays_supported` and the `spdisplays_notsupported`
  negation spelling in sibling fields:
  https://gist.github.com/Akemi/0e8d68d5b7996f74c0af05b4e1948dd5
- sergev's gist — the M1 text rendering "Metal Family: Supported, Metal
  GPUFamily Apple 7" (macOS Monterey era):
  https://gist.github.com/sergev/a0033f59fdf36ad074dfb5d422f74c01
- Studyraft — the "Metal Support: Metal 3" text renderings on M1 Pro / M2 Max
  (Ventura-era): https://studyraft.com/find-out-graphics-card-and-processor-on-macbook-pro/
- This machine, verified 2026-09-14: Apple M1 Pro, macOS 26.4.1 (Build 25E253),
  `"spdisplays_mtlgpufamilysupport": "spdisplays_metal4"`, plain and full
  detail byte-identical at 2682 bytes.
