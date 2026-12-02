# Fan Topology and the Alphacool ES Guardian GPU Fan Hub

**Date:** 2026-07-20
**Hardware:** ASUS board (nct6799 super-IO), 2x RTX PRO 6000 Blackwell Server
Edition (PASSIVELY COOLED -- no GPU fans, chassis airflow only)

## Fan Topology (mapped empirically 2026-07-20)

| Physical fan | Header | nct6799 sysfs | Notes |
|---|---|---|---|
| CPU cooler | (unknown label) | hwmon2 fan2 / pwm2 | Follows CPU temp; ~690 RPM idle, ~1300 under all-core load |
| Rear chassis exhaust | (unknown label) | hwmon2 fan3 / pwm3 | ~1400 idle / ~2500 load; BIOS curve follows CPU temp |
| 2x Arctic S12038-8K -> GPUs | CHA_FAN4 via ES Guardian hub | expected hwmon2 fan4 / pwm4 | Blow directly into the two passive GPUs. See hub section |
| CPU_FAN header (fan1) + CPU_Opt (asusec) | -- | 0 RPM | Unpopulated; board does NOT enforce CPU_FAN boot check |

Mapping method: disconnect one fan, see which sysfs input drops to 0; brief
all-core CPU load (`for i in $(seq $(nproc)); do (while :; do :; done) & done`)
to see which fans ramp with CPU temp.

Temp sensors: k10temp (hwmon3) CPU Tctl; asusec (hwmon4) temp1=CPU,
temp2=CPU Package, temp3=Motherboard; GPU via nvidia-smi. asusec T_Sensor
(temp4) reads -62C = not connected.

## Arctic S12038-8K fan specs (official spec sheet, arctic.de)

| Property | Value |
|---|---|
| Size / speed | 120x120x38mm, 800-8000 RPM, PWM (25 kHz) |
| Current nominal | 2.2 A at 12 V (26 W) PER FAN |
| Current maximum | 3.2 A PER FAN (Arctic: header must supply >= 3.2 A) |
| Airflow / pressure | 220 CFM / 37 mmH2O |
| Bearing | dual ball bearing, brass housing, continuous-operation rated |

NEVER plug these into a motherboard fan header (~1 A rating) -- 2.2-3.2 A per
fan will damage it. Hub or PSU only.

Power math for our 2 fans: 4.4 A nominal / 6.4 A peak. Alphacool REQUIRES the
hub's second power connector for fans over 1.5 A each -> with these fans BOTH
Molex inputs must be fed (from the SAME PSU: Y-splitter or second peripheral
cable). NEVER feed the two hub power inputs from two different PSUs -- the
12V rails are paralleled on the hub; the second PSU back-feeds and trips OCP
(observed 2026-07-20, PSU shut down, no damage).

## Why the GPU fans matter more than usual

The RTX PRO 6000 Blackwell Server Edition has NO onboard fans. All GPU cooling
comes from the two Arctic S12038-8K (120x38mm, up to 8000 RPM server fans)
pushed by the hub. Observed: GPUs at 62-65C under sustained single-stream
inference (chassis closed, all fans running). BIOS fan curves see only
CPU/board temps, NOT GPU temps -- the GPU fans never ramp on GPU load unless
we add OS-level control (open item).

## Alphacool ES Guardian 4Port Powerfan Hub -- specs

(Source: shop.alphacool.com product page, saved 2026-07-20)

| Property | Value |
|---|---|
| Power input | 2x 4-pin Molex from PSU (NOT from the fan header) |
| Continuous / max current | 12A / 16A at 12V (why it can drive the Arctics; a mobo header cannot) |
| Fan ports | 4x 4-pin PWM |
| Mainboard link | 1x 4-pin PWM cable (400mm): receives PWM duty, returns one RPM signal |
| Monitoring config | 4-way DIP switch: per-port monitoring on/off |
| Extras | Speaker port (piezo alarm on fan failure), 2x CAN-bus (needs Alphacool CAN controller), per-port status LEDs |
| Size | 120 x 38 x 18 mm |

## Tach semantics (IMPORTANT -- this is the failure detection)

- The hub forwards to the mainboard the RPM of the FIRST ACTIVE (monitored)
  fan port.
- If ANY monitored fan is defective, the hub forwards NO RPM signal (0 RPM).
- Therefore: mainboard reading 0 RPM on the hub header == alarm condition
  covering ALL monitored fans, not just the first.
- Corollary: DIP switches must be ON exactly for the POPULATED ports. A
  monitored-but-empty port counts as a defective fan and suppresses the tach
  signal permanently -- the likely cause when the header reads 0 RPM even
  though the fans spin.

## Diagnosis: header reads 0 RPM though fans spin

Checked 2026-07-20 (fans on CHA_FAN4 via hub, pwm4 outputting ~69 percent,
all nct6799 fan inputs 0 except CPU fan). Causes in order of likelihood:

1. DIP switches ON for EMPTY ports: monitored+empty counts as defective ->
   hub suppresses the RPM signal entirely (official semantics). With 2 fans
   on 4 ports, an all-ON default produces exactly this.
2. All DIP switches OFF: no port is "active", nothing is forwarded.
3. Port numbering: on related Alphacool controllers, fans must sit in the
   correct numbered ports (start at port 1) for tach/control to work. If DIP
   config alone does not fix it, move fans to ports 1+2, DIP 1+2 ON.
4. Only then suspect the mainboard PWM cable or the CHA_FAN4 -> nct6799
   index mapping.

## Control path

- PWM: the hub passes the header's PWM duty to all 4 ports -> pwm4 on nct6799
  controls both GPU fans together (all pwm channels currently mode=5,
  BIOS/firmware auto).
- The Arctics are PSU-powered via the hub, so they spin regardless of
  mainboard state; only speed control and monitoring go through CHA_FAN4.

## RESOLUTION (2026-07-20): hub retired, fan2go controls GPU fans

The hub debug dead-ended (no tach and no PWM response through the hub link in
any DIP/port combination; zero community reports exist for this product).
Final wiring drops the hub for signal purposes:

- Each Arctic S12038-8K is PSU-powered via its own SATA adapter (2.2-3.2 A
  per fan CANNOT come from a header)
- Signal-only connections to chassis headers: tach+PWM work fine there
  (during debugging a fan pulsed on/off ~2s at 100 percent duty when it was
  briefly header-POWERED -- that was the header e-fuse tripping; the sysfs
  channel mapping does not match CHA_FANn silkscreen labels 1:1, verify
  empirically)
- Verified mapping on this node: GPU fan A = nct6799 fan3/pwm3, GPU fan B =
  fan4/pwm4

**fan2go** (v0.15.0, single Go binary at /usr/local/bin/fan2go, config at
/etc/fan2go/fan2go.yaml, systemd service fan2go.service enabled) now drives
both fans from max(GPU0, GPU1, CPU-assist) temperature -- fan2go has NATIVE
NVIDIA NVML sensor support (devices nvidia-10DE2BB5-0100/-0300), no wrapper
scripts needed. It calibrated each fan's PWM-to-RPM curve on first start and
holds manual PWM mode (the EC does not fight it in practice).

Verified closed loop (dual-GPU burn test): 36C idle -> 20 percent (2.7k RPM);
55C -> 40 percent; 64C -> 65 percent; 69C -> 78 percent (6.5k RPM); cooldown
ramps back down. Previously the fans NEVER responded to GPU load at all
(BIOS only sees CPU temps; GPUs are passively cooled).

## Thermal validation (2026-07-20, chassis OPEN, 500 W power limit)

Cards limited to 500 W each (`nvidia-smi -pl 500`, from 600 W stock; NOT
reboot-persistent -- needs a boot service if kept).

Sustained burn, 2x500 W for 10 min: plateau 76-78C from minute 2 onward,
fans at 92-94 percent (7.2k/6.5k RPM), instant recovery on load stop.
Margin to 85C: 7-9C. NOTE: at stock 600 W the fans would saturate; 500 W cap
and this fan curve are a matched pair. Re-test with chassis CLOSED before
trusting numbers in production.

Thermal cycling (3x, heat to 73C under 2x500 W, coast to 49C):
heatup 20/35/40 s (lengthening as heatsink mass warm-soaks), cooldown stable
50-56 s. Bursty loads cycle comfortably in the 49-77C band.

Estimated fan current at 94 percent duty (~91 percent max RPM, cube law):
~1.7 A / ~20 W per fan -- fine per dedicated SATA line, ~3x a mobo header
rating (do not move them back to headers for power).

## Closed-chassis validation (2026-07-20, front+rear chassis fans reconnected)

Same 2x500 W 10-minute burn with the case closed: GPU plateau 77-78C at 94
percent fan duty -- within 1C of the open-chassis result; the chassis fans
(nct6799 fan1 ~1.1k and fan5 ~1.9k RPM, BIOS auto curves) fully compensate.
GPU cooling at 500 W is production-validated for the closed case.

New finding: CPU sustains 84-85C during the GPU burn (idles ~60C) -- it
bathes in the GPU exhaust and is now the hottest part of the box under GPU
load. Within Ryzen limits (~95C) but worth improving: the chassis fans could
be added to fan2go so case airflow ramps with GPU temperature too (currently
their BIOS curves only see CPU package temp).

## GPU-to-CPU thermal coupling experiment (2026-07-20, closed chassis)

Question: does the GPU heat spreader plate (RTX 6000 Pro has one side bare)
radiate/conduct into the adjacent CPU? The GPU airstream is ducted by
3D-printed channels, so air coupling should be minimal.

Method: (A) 2-core pure CPU spin, GPUs idle, 3 min; (B) 2x500 W GPU burn,
6 min; sample GPU temps, CPU die (k10temp Tctl), CPU socket (asusec temp1),
motherboard (asusec temp3) every 5 s.

Result: NO measurable coupling.
- Phase A (CPU only): Tctl 58 -> 89C, socket 49 -> 79C. Two boosting cores
  alone out-heat anything the GPU burn ever caused.
- Phase B (GPU burn): Tctl jumped 60 -> 84C within 26 s -- BEFORE the GPUs
  were hot (69C, still climbing) -- then stayed at exactly 84C for 6 min
  while GPUs climbed 9C more. Zero correlation with GPU temp. The jump is
  the burn's own CPU submit threads (2 busy cores), same signature as A.
- Motherboard sensor: +2C over 6 min of 1 kW GPU load. The ducting works.

Corollary findings:
- "CPU hits 80s at idle" reports = Ryzen boost hotspot behavior on 1-2 busy
  cores (k3s bursts, submit threads); normal, but amplified by:
- CPU fan curve is asleep: ~690 RPM throughout a Tctl 89C excursion (BIOS
  auto). Fix the BIOS CPU curve or hand pwm2 to fan2go (open item below).

## Remaining open items

- [ ] Node health check: alert if fan3/fan4 tach reads 0 while pwm > 0
      (fan2go also logs errors when RPM does not match expectation)
- [ ] fan2go + config belongs in the provisioner/zarf for fleet nodes with
      this fan setup (currently hand-installed on this node only)
- [ ] Hub (Alphacool ES Guardian) kept as spare; its mainboard signal link
      was never proven functional -- suspect unit or misunderstood design.
      If reused: feed BOTH Molex inputs from the SAME PSU (2.2A/fan rule)
