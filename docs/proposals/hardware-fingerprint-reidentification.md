# Hardware fingerprint re-identification

The problem this proposal solves: an inference node's identity is a UUID minted on
first boot and persisted in its own SQLite, so a machine whose node software is
removed and reinstalled registers as a brand-new node while the previous record
lingers with its history and its deployments (the incident: one physical machine,
two `inference_nodes` rows both named `host-f`, a deployment desired on the
dead row rendering as a serving API forever). This proposal
records the design for collecting the machine-identity signals that survive a
reinstall and recognizing the machine from them.

The two settled decisions, from the design review:

- **Shape: a hierarchical exact-match ladder.** No score, no threshold — signals
  ranked by strength, a match at the strongest tier both sides can answer, and
  ambiguity shown, never auto-picked.
- **Computation site: the control plane.** The lifecycle manager reports raw
  signals; the control plane computes, stores, and matches. The node stays a
  reporter, and the matching rule lives where the history it matches against
  lives, so the rule can evolve without node software updates.

## The signals and their tiers

Ranked strongest first. Every signal is optional at read time — an unreadable or
absent value is an honest absence, and the ladder simply answers from the tiers
below it.

| Tier | Signal | Source | Survives | Notes |
|---|---|---|---|---|
| 1 | TPM EK public key | the TPM's endorsement key public half (`tpm2_readpublic` on the EK handle on Linux) | board swap only | created at TPM manufacture, cannot be copied to another chip, and cannot be spoofed the way SMBIOS strings can — the strongest software-readable anchor; absent on macOS (no TPM) and on VMs without a vTPM, and a vTPM is per-VM |
| 2 | DMI product UUID | `/sys/class/dmi/id/product_uuid` | board swap only | root-only file; spoofable by a hypervisor or firmware override — ranked below the TPM for exactly that |
| 3 | System serial | `/sys/class/dmi/id/product_serial` | board swap only | root-only file |
| 4 | Board serial | `/sys/class/dmi/id/board_serial` | board swap only | root-only file |
| 5 | Chassis serial | `/sys/class/dmi/id/chassis_serial` | chassis swap | root-only file; often equals tier 3/4 on commodity servers |
| 6 | Machine id | `/etc/machine-id` | node reinstall, not OS reinstall | world-readable; the OS installation's identity |
| 7 | GPU UUID set | the compute devices' `provider_device_id` values, sorted | GPU changes shrink the set | already reported today through `NodeHardwareInventory` |
| 8 | Disk serial set | the local disks' serials, sorted, removable disks excluded | disk changes shrink the set | NVMe serials world-readable under sysfs; SATA serials ride the install-time grant; the system disk carries the identity, added data disks do not make a new machine |
| 9 | MAC set | physical network interfaces' addresses, sorted | NIC changes | world-readable; physical interfaces only |

The signal set is the industry's own: Microsoft's Windows Autopilot — the
largest production system for recognizing a machine across reinstalls — requires
SMBIOS UUID, MAC address, and a unique disk serial number as its minimum ("these
fields are the best logic to identify a device"), with the TPM's `EkPub` in its
full required set; our tiers are those signals plus the serials, ranked and
exact-matched instead of folded into an opaque hash.

Two rules about the sets: the GPU set, the disk serial set, and the MAC set match
when the live set
contains the recorded one (recorded ⊆ live) — the record may predate a card,
disk, or
interface that was added later, and additions do not change which machine this
is. The live set being strictly smaller than the recorded one (a card or disk
left the
machine) is not a match at that tier: removal changes the machine's identity,
and that case is left to the operator's judgment with every candidate shown.
Exact single-value tiers match on equality after normalization, and the
normalization is deliberately cross-platform: lowercased, whitespace-trimmed, and
with the reader's dressing stripped — Windows reports the SMBIOS UUID braced and
uppercase (`{4C4C4544-...}`), Linux lowercased and bare, macOS bare — because it is
one firmware value read three ways, and a machine that switched operating systems
must match itself. DMI serials are trimmed and case-folded the same way; MACs are
lowercased colon-separated.

**An operating system switch is the design's own test.** The tiers above
machine-id are hardware facts — the TPM's endorsement key lives on the TPM chip,
the SMBIOS system UUID and the system,
board, and chassis serials live in the board's firmware, GPU UUIDs live on the
card, disk serials on the disks, MACs on the interfaces — so the same machine
reading them from Windows, from
Linux, or from macOS reads the same values, and the ladder recognizes it across
the switch. Only machine-id is an operating system installation's identity
(Linux's `/etc/machine-id`, Windows' `MachineGuid`), and an OS switch necessarily
mints a new one; that is exactly why it is ranked below every hardware tier. A
dual-boot machine reports the same firmware identity from both installations and
is one machine — correctly, because it is one machine. Two cheap boards that ship
duplicate or all-zero SMBIOS UUIDs (an old OEM sin, and every VM clone — vApp
templates keep one BIOS UUID across all their clones by default) are the
ladder's ambiguity case: a tier that cannot separate candidates is shown with all
of them, never auto-picked, and an all-zero UUID is an honest absence that falls
to the serial tiers.

The root-only tiers are a real constraint, not a footnote: the lifecycle manager
runs as the unprivileged service account, and `product_uuid`, `product_serial`,
`board_serial`, and `chassis_serial` are `0400 root`. The install procedure —
which runs as root — grants the service account read access to those four files
(a udev rule or a filesystem ACL, one documented step), and the same grant covers
the two privileged-adjacent reads the research tiers need: the TPM's endorsement
key public half (readable without owner authorization on most firmware, but not
worth betting the ladder on) and SATA disk serials (NVMe serials are
world-readable under sysfs; SATA serials are not). A node installed without
the grant reports the strong tiers as absences and the ladder answers from
machine-id, GPU UUIDs, disk serials where readable, and MACs, which are all
unprivileged-readable. The
capability stays reachable from the control plane under the node's own account;
the privilege grant is an install-time decision, documented in the install
procedure, never a runtime elevation.

## The wire shape

The signals are raw facts and live where the contract already keeps each fact's
family. No new top-level message, no duplicate vocabulary:

- `SystemIdentity` gains `product_uuid`, `serial` (the product serial), and
  `chassis_serial`.
- `BaseboardIdentity` gains `serial` (the board serial).
- `OperatingSystemIdentity` gains `machine_id`.
- `NodeHardwareInventory` gains `tpm_ek_public_key` — the endorsement key's
  public half, one opaque string exactly as the TPM library renders it; it is not
  a DMI fact and belongs to no DMI message, it is the security chip's own
  identity and sits on the inventory beside the DMI messages.
- `NodeHardwareInventory` gains `network_interface_mac_addresses`, the physical
  interfaces' MACs: an interface is physical when `/sys/class/net/<if>/device`
  exists — bonds, bridges, veths, tun/tap, and containers' interfaces are
  software artifacts an operator can rebuild, and a fingerprint made of them
  would survive nothing worth surviving.
- `NodeHardwareInventory` gains `disk_serial_numbers`, the local disks' serials
  with removable disks excluded, sorted.
- GPU UUIDs need no new field: `ComputeDevice.provider_device_id` already
  carries them.

**The signals per platform, and what each collector reads:**

| Tier | Linux | macOS | Windows |
|---|---|---|---|
| TPM EK public key | `tpm2_readpublic` on the EK handle (`tpm2-tools`) | none — Apple has no TPM, an honest absence (the Secure Enclave is not a TPM) | the platform's TPM APIs (the same `EkPub` Autopilot reads) |
| Product UUID | `/sys/class/dmi/id/product_uuid` | `SPHardwareDataType`'s hardware UUID (the SMBIOS system UUID) | `Win32_ComputerSystemProduct.UUID` |
| System serial | `/sys/class/dmi/id/product_serial` | `SPHardwareDataType`'s serial number | `Win32_ComputerSystemProduct` / `Win32_BIOS` serial |
| Board serial | `/sys/class/dmi/id/board_serial` | the same serial (Apple boards carry one) | `Win32_BaseBoard.SerialNumber` |
| Chassis serial | `/sys/class/dmi/id/chassis_serial` | the same serial | `Win32_SystemEnclosure.SerialNumber` |
| Machine id | `/etc/machine-id` | none — an honest absence, macOS has no per-install machine id | `MachineGuid` (registry) |
| GPU UUID set | the NVIDIA provider's device UUIDs | none — Apple GPUs carry no UUID, an honest absence | the NVIDIA provider's device UUIDs |
| Disk serial set | NVMe serials under `/sys/class/nvme`, SATA serials through the install-time grant | `SPNVMeDataType` / `SPSerialATADataType` serials | `IOCTL_STORAGE_QUERY_PROPERTY` — Autopilot's own documented read |
| MAC set | physical interfaces under `/sys/class/net` | physical interfaces | physical adapters |

Every UUID and serial in the table is the same firmware value read through a
different API, which is what makes an operating system switch survivable; the
machine-id row is the only one that is per-installation by nature.

The collectors' state today, honestly: Linux has a collector and reads the model
facts, but not yet the UUID and serials — slice 1 adds them. macOS has a collector
that reads model facts only; slice 1 adds the serial and the hardware UUID from
`system_profiler`, which needs no privilege. Windows has no collector at all, and
the node software does not ship a Windows build today — so a Windows-era record
cannot exist yet, and a machine that switches from Windows to Linux has nothing on
this side to be recognized against. The Windows column of the table is the
collector to build when a Windows build ships: the same SMBIOS facts through WMI,
`MachineGuid` for the machine-id tier, physical adapters' MACs, and the NVIDIA
provider's device UUIDs — plus the cross-platform normalization above, without
which a braced uppercase Windows UUID would never match the same machine's
lowercase Linux one. Until that build exists, a Windows node is an honest absence
and the ladder simply does not match it.

## Storage and matching

One table, `inference_node_hardware_identity`:

- `inference_node_id` (primary key, the owning registration),
- `signals` (the raw reported values, one JSON column — the DMI strings, the TPM
  EK public key, machine-id, MAC list, GPU UUID list, disk serial list, each
  null when absent),
- `answered_at` (when the signals were last refreshed by a snapshot),
- plus one plain column per single-value tier (`tpm_ek_public_key`,
  `product_uuid`, `system_serial`,
  `board_serial`, `chassis_serial`, `machine_id`) for the operator-visible read
  and for a future index; the set tiers stay in the JSON.

The ladder is computed, not stored: matching reads the candidate rows' signals
and walks the tiers. Fleets are dozens to low hundreds of nodes; an exact-match
walk over that is not a query-plan problem, and computing the ladder at
match time means a rule change never needs a data migration.

**When matching runs:** on the first snapshot a node registration carries after
its identity signals arrive (a brand-new `inference_node_id` reporting hardware
identity), against every other node row that has signals. Three outcomes:

- **No candidate** — the normal new machine; nothing is proposed.
- **One candidate** — the re-link proposal is stored and shown to an operator.
- **Several candidates** (identical machines whose distinguishable tiers are
  absent, or a genuine clone) — the ambiguity is stored and shown, all
  candidates named, and nothing is auto-picked.

The proposal names the tier the match answered from — "matched on board serial" —
because an operator confirming a merge of node history must know what the
machine was recognized by.

## The re-link: re-adopt the old identity on the node

The issue's preferred mechanics, kept: after an operator confirms the proposal,
the control plane returns the previous `inference_node_id` to the node over the
management stream and the node persists it in place of its minted one. Every
existing reference — replicas, error reports, console log streams, audit rows —
keeps pointing at the original id; no data migration at all.

The contract addition is one control-plane message: `AdoptIdentity`, carrying
the `inference_node_id` to re-adopt. The node's rules for accepting it are
strict, because this is the one message that rewrites who a machine is:

- only a node whose identity was **minted** may adopt — a configured
  `INFERENCE_NODE_ID` was an operator's deliberate decision and is never
  overridden;
- only once per process (an adopted identity is persisted; a second message is
  refused loudly as a control-plane defect);
- the node writes the adopted id in the same transaction discipline the identity
  row already uses, then reconnects with it — the reconnecting hello naming the
  old id is the completion signal, exactly the shape the software-update switch
  uses.

The reconnected node still presents the certificate of the new id it registered
under, the **superseded registration**, and renews it at once for the adopted id.
That renewal completes the re-link on the control plane: in the transaction that
issues the new certificate, the superseded registration is removed the way the
Remove action removes a node (its certificates revoked, its sessions ended, an audit
record naming "hardware fingerprint identity adoption"), so the Servers page lists
the machine once. Not at the confirmation: until the renewal, the superseded
registration's certificate is the only one the machine can connect with.

A declined proposal registers the machine as the new node it claimed to be, and
both the confirmation and the decline write audit ledger rows — the merge of a
node's history is an operator action the audit trail must name.

## Privacy

These are the sensitive facts, which is why the platform once decided not to
collect them (this proposal reverses the collection half of that decision; the
publication half stands):

- **Tested-system snapshots keep stripping them.** The sanitization list in
  `docs/proposals/ai-deploy-profiles/hardware-identity-and-matching.md` gains
  the new fields: DMI product UUID, all serials, the TPM endorsement key's
  public half, machine-id, disk serials, MAC addresses.
  GPU UUIDs and PCI bus addresses are already on that list.
- **The panel shows them deliberately**, in the node's machine detail — the same
  place the DMI model facts render today — never in a broadcast surface.
- **Error report packages may carry them**: they are diagnostic facts, not
  credentials, and a support package that cannot name the machine it came from
  is half a package. The redaction rules are unchanged — credentials, tokens,
  license keys, and signed URLs are redacted; these are not.
- **Retention** is the node row's retention: the signals die with the
  registration they identify, and the re-link does not preserve the superseded
  registration's signals beyond its own removal.

## Naming

One name, everywhere the concept appears: **hardware fingerprint** — the
computed match key and the operator-facing words ("This looks like the machine
previously registered as ⟨name⟩; matched on its hardware fingerprint"). The
collected facts are not "the fingerprint": they are DMI identity facts, the
machine-id, MAC addresses, and compute device ids, each already belonging to
its own vocabulary. Code, contract, database, docs, UI, and commit messages say
hardware fingerprint for the computed thing and nothing else.

## Implementation order

1. **Node collection and contract fields** — the DMI reads (with the honest
   absence on permission denied), the TPM EK public key, machine-id,
   physical-interface MACs, the disk serials, the
   Apple serial/UUID, the proto fields, the regenerated bindings, and the
   snapshot-strip list updated in the same change.
2. **Control-plane storage and the ladder** — the table, the snapshot ingest
   writing it, the tier walk, the match on first identity report, the stored
   proposal with its tier and candidates.
3. **The re-adopt message** — `AdoptIdentity` in the contract, the node's
   acceptance rules and persistence, the reconnect completion.
4. **The operator surface** — the proposal on the Servers page with confirm and
   decline, the audit rows, and the machine detail's new fields. The machine
   detail today is a raw JSON dump of the inventory; slice 1 would leak the
   signals into it automatically, which is the opposite of deliberate display —
   so this slice also gives the machine detail a structured identity section
   (the fingerprint's match state beside the signals it answered from), and the
   raw dump stops being where an operator first meets them.
5. **The install procedure** — the documented udev/ACL step granting the service
   account the four root-only DMI files, the TPM's endorsement-key read, and the
   SATA serial reads.
6. **The Windows collector, when the node software ships a Windows build** — the
   same SMBIOS facts through WMI (`Win32_ComputerSystemProduct` for the UUID and
   system serial, `Win32_BaseBoard` and `Win32_SystemEnclosure` for the board and
   chassis serials), the TPM's endorsement-key public half through the platform's
   TPM APIs, `MachineGuid` for the machine-id tier, physical adapters'
   MACs, disk serials through `IOCTL_STORAGE_QUERY_PROPERTY`, and the NVIDIA
   provider's device UUIDs; the cross-platform normalization
   is slice 2's rule and is what makes the Windows-era and Linux-era records of
   one machine match. Until this slice exists, a Windows node is an honest
   absence and cannot be matched.

Each slice lands with its tests; the reinstall scenario (a fixture machine whose
fingerprint matches a dead registration) is the acceptance thread that runs
through all of them, and the operating-system-switch scenario — the same fixture
machine reporting once with the Linux readings and once with the Windows readings
of the same firmware values — is slice 6's.

## Methods considered and not used

The research record behind the tier list, so nobody re-litigates it from scratch:

- **Windows Autopilot's hardware hash** (Microsoft's Autopilot FAQ,
  learn.microsoft.com/en-us/autopilot/faq) is the closest production sibling: it
  requires SMBIOS UUID, MAC address, and a unique disk serial as its minimum,
  with the TPM's `EkPub` in its full set — our tiers are those signals, ranked
  and exact-matched. Its matching is a fuzzy 4K hash that tolerates small
  changes because Microsoft must match zero-touch at carrier scale; our
  operator-confirmed ladder covers the same partial-change tolerance with the
  set tiers' subset rule, and every match is explainable ("matched on board
  serial") instead of opaque.
- **TPM endorsement key** (TCG, "TPM 2.0 Keys for Device Identity and
  Attestation"): the EK certificate identifies one TPM, is created at
  manufacture, and cannot be copied to another chip — tier 1. The stronger
  construction above it, IEEE 802.1AR IDevID (OEM-signed device identity
  certificates), needs an OEM/CA provisioning chain this platform has no reason
  to build; the EK public half alone gives the anchor.
- **PUFs, RF fingerprinting, behavior fingerprinting** (clock skew, resource
  usage — see the ACM SoK "A Taxonomy for Hardware-Based Fingerprinting in the
  Internet of Things"): the academic frontier. PUFs are silicon-level and not
  readable from commodity servers; RF and behavior fingerprints are statistical
  classifiers, not exact-match identities — they answer "which device class
  behaved like this", not "is this the machine that re-registered". Deliberately
  not used: our problem is re-identification with an operator in the loop, not
  adversary resistance.
- **The duplicate-UUID reality**: vApp-template clones keep one BIOS UUID across
  every clone by default (VMware KB 2002506), and macOS VM serials derive from
  that same BIOS UUID — so a cloned fleet is the expected duplicate case, not
  the exception. The ladder's answer is to show every candidate; a fuzzy hash
  would silently merge clones.

## Acceptance criteria

- A node reports the identity signals; every absent signal is an absence, never
  an error, and a node without the install-time permission grant still reports
  every unprivileged tier.
- A node with a TPM reports the endorsement key's public half; a node without
  one (macOS, a VM without a vTPM) reports its absence, and the ladder answers
  from the tiers below.
- The control plane stores the signals and answers a registration's fingerprint
  match: no candidate, one candidate with its tier named, or an ambiguity with
  every candidate named.
- The same machine's firmware UUID matches across its readers' spellings — the
  braced uppercase Windows form, the lowercase Linux form, macOS' bare form —
  because normalization strips the dressing, tested at the matcher.
- The disk and GPU set tiers match on the subset rule: a machine that gained a
  disk or a card still matches its record, and one that lost either does not
  match at that tier, tested at the matcher.
- The confirmed proposal re-adopts the old identity on the node; the node's
  history is continuous (one record; replicas, error reports, and console log
  streams under one id); the decline registers a new node; both are audited.
- A configured `INFERENCE_NODE_ID` is never overridden.
- Published tested-system snapshots strip the new fields, tested.
- One name: hardware fingerprint, in the contract, the database, the panel, and
  this document's vocabulary everywhere else.
