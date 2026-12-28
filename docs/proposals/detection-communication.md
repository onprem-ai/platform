# How much detail should an inapplicable provider report?

[Hardware detection](../architecture/hardware-detection.md) supplies the
dependency form and the platform gate reports known providers even when
they cannot run. `NotApplicableProviderStubs` supplies a provider name
and a platform reason without probing the machine.

Should those providers also enumerate every expected dependency? The
proposal is to keep the row set identical on different machines, including
when a prerequisite failed, and let only values and verdicts vary.

- Distinguish an unsupported platform from missing hardware and a blocked
  probe. Give a reason for each blocked or failed check and include the
  command and result whenever a probe ran.
- Compare the rows and reasons from `doctor` and the Servers page on two
  platforms and with a failed prerequisite.
- If the extra rows are useful for diagnosis but make the page hard to
  scan, consider a filter for inapplicable rows.
