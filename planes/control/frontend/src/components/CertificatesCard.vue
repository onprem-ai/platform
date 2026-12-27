<!-- src/components/CertificatesCard.vue -->
<template>
  <Card :id="ConfigPageSectionIds.Certificates">
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <ShieldCheck class="h-5 w-5" />
        Certificates
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        The root CA that signs every certificate of this control plane, the certificate
        browsers, API clients and inference nodes see, and every certificate in use.
      </p>
    </CardHeader>
    <CardContent class="space-y-6">
      <ApiFailureMessage
        v-if="loadError !== null"
        :failure="loadError"
        data-testid="certificates-load-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />

      <!-- Root CA -->
      <section class="space-y-2" data-testid="certificates-root">
        <h3 class="text-sm font-medium">Root CA</h3>
        <div class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
          <span class="text-muted-foreground">Name:</span>
          <span data-testid="certificates-root-name">{{ view?.root.common_name ?? ABSENT }}</span>
          <span class="text-muted-foreground">SHA-256 fingerprint:</span>
          <span class="flex items-center gap-1">
            <code class="break-all" data-testid="certificates-root-fingerprint">{{ view?.root.sha256_fingerprint ?? ABSENT }}</code>
            <Button
              variant="ghost"
              size="icon"
              class="h-6 w-6 shrink-0"
              title="Copy SHA-256 fingerprint"
              :disabled="view === null"
              @click="view && copyToClipboard(view.root.sha256_fingerprint)"
            >
              <Copy class="h-3.5 w-3.5" />
            </Button>
          </span>
          <span class="text-muted-foreground">Expires:</span>
          <span data-testid="certificates-root-expiry">{{ formatDate(view?.root.not_valid_after ?? null) }}</span>
        </div>
        <p class="text-xs text-muted-foreground">
          Install the root CA in your browsers to trust this control plane. Verify the
          fingerprint through a trusted channel first. Only the public certificate is
          downloaded or copied; a client that takes it pasted, such as a Grafana data
          source, takes the copied text.
        </p>
        <div class="flex flex-wrap gap-2">
          <Button as-child variant="outline">
            <RouterLink :to="documentationPageLocation(BROWSER_TRUST_DOCS)">
              <BookOpen class="h-4 w-4" />
              Installation Instructions
            </RouterLink>
          </Button>
          <Button
            variant="outline"
            data-testid="certificates-root-copy"
            title="Copy the root CA as PEM text, for a client that takes it pasted, such as a Grafana data source"
            @click="copyRootCertificate"
          >
            <Copy class="h-4 w-4" />
            Copy Root CA
          </Button>
          <Button as-child variant="outline">
            <a href="/api/certificates/ca.crt" :download="view?.root.download_filename ?? 'onprem-ai-root-ca.crt'">
              <Download class="h-4 w-4" />
              Download Root CA
            </a>
          </Button>
          <span class="inline-flex items-center gap-1">
            <Button
              variant="outline"
              data-testid="certificates-rotate"
              :disabled="!canRotate"
              @click="openRotateDialog"
            >
              <RotateCw class="h-4 w-4" />
              Rotate Root CA
            </Button>
            <InfoHint v-if="!canRotate" data-testid="certificates-rotate-why" :text="rotateDisabledReason" />
          </span>
        </div>
      </section>

      <!-- Additional names, on every certificate this control plane issues itself -->
      <section class="space-y-2" data-testid="certificates-additional-names">
        <h3 class="flex items-center gap-1 text-sm font-medium">
          Additional names
          <InfoHint :text="ADDITIONAL_NAMES_INFO" />
        </h3>
        <div class="flex flex-wrap items-center justify-between gap-2 text-xs">
          <span class="break-all" data-testid="certificates-additional-names-list">{{ additionalNamesText }}</span>
          <span class="inline-flex items-center gap-1">
            <Button
              size="sm"
              variant="outline"
              data-testid="certificates-edit-names"
              :disabled="!canChangeCertificates || view === null"
              @click="openNamesDialog"
            >
              <Pencil class="h-4 w-4 mr-2" />
              Edit names
            </Button>
            <InfoHint
              v-if="!canChangeCertificates || view === null"
              data-testid="certificates-edit-names-why"
              :text="!canChangeCertificates ? ADMINISTRATORS_ONLY : 'The certificates could not be read; the message above says why.'"
            />
          </span>
        </div>
      </section>

      <!-- The lowest TLS version, per port -->
      <section class="space-y-2" data-testid="certificates-minimum-tls">
        <h3 class="flex items-center gap-1 text-sm font-medium">
          Minimum TLS version
          <InfoHint :text="MINIMUM_TLS_INFO" />
        </h3>
        <div
          v-for="port in EDGE_PORTS"
          :key="port"
          class="flex flex-wrap items-center justify-between gap-2 text-xs"
          :data-testid="`certificates-minimum-tls-${port}`"
        >
          <span>{{ PORT_TITLES[port] }}</span>
          <Loader2
            v-if="!answered"
            class="h-3.5 w-3.5 animate-spin text-muted-foreground"
            :data-testid="`certificates-minimum-tls-${port}-loading`"
          />
          <span v-else class="inline-flex items-center gap-1">
            <select
              :value="minimumTlsOf(port)?.minimum_tls_version ?? ''"
              :aria-label="`Minimum TLS version for ${PORT_TITLES[port]}`"
              :data-testid="`certificates-minimum-tls-${port}-select`"
              :disabled="minimumTlsDisabledReason(port) !== null || busy"
              class="h-8 rounded-md border border-input bg-background px-2 text-xs disabled:opacity-50"
              @change="chooseMinimumTls(port, ($event.target as HTMLSelectElement).value as MinimumTlsVersion)"
            >
              <option v-if="minimumTlsOf(port) === null" value="" disabled>N/A</option>
              <option v-for="option in TLS_OPTIONS" :key="option.version" :value="option.version">
                {{ option.label }}
              </option>
            </select>
            <InfoHint
              v-if="minimumTlsDisabledReason(port) !== null"
              :data-testid="`certificates-minimum-tls-${port}-why`"
              :text="minimumTlsDisabledReason(port) ?? ''"
            />
          </span>
        </div>
        <ApiFailureMessage
          v-if="minimumTlsError !== null"
          :failure="minimumTlsError"
          data-testid="certificates-minimum-tls-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />
      </section>

      <!-- Public certificate, per surface -->
      <section class="space-y-3" data-testid="certificates-public">
        <h3 class="text-sm font-medium">Public certificate</h3>
        <div
          v-for="surface in surfaces"
          :key="surface.endpoint"
          class="space-y-2 rounded border p-3"
          :data-testid="`certificates-public-${surface.endpoint}`"
        >
          <div class="text-sm font-medium">{{ SURFACE_TITLES[surface.endpoint] }}</div>
          <!-- Where the port's certificate comes from: a dropdown of the three sources.
               Choosing another one opens the confirmation below; cancelled, the
               dropdown shows the source in use again. A source that cannot be chosen
               is a disabled option with its reason in short, and the full reasons are
               behind the hint beside the dropdown. -->
          <div class="flex flex-wrap items-center gap-2 text-xs">
            <span class="text-muted-foreground">Certificate source:</span>
            <select
              :value="surface.view?.certificate_source ?? ''"
              :aria-label="`Certificate source for ${SURFACE_TITLES[surface.endpoint]}`"
              :data-testid="`certificates-source-${surface.endpoint}-select`"
              :disabled="sourceSelectDisabledReason(surface.view) !== null"
              class="h-8 rounded-md border border-input bg-background px-2 text-xs disabled:opacity-50"
              @change="onSourceChange(surface.endpoint, $event)"
            >
              <option v-if="surface.view === null" value="" disabled>N/A</option>
              <option
                v-for="option in SOURCE_OPTIONS"
                :key="option.source"
                :value="option.source"
                :disabled="sourceDisabledReason(surface.view, option.source) !== null"
                :data-testid="`certificates-source-${surface.endpoint}-${option.source}`"
              >{{ sourceOptionLabel(surface.view, option) }}</option>
            </select>
            <InfoHint
              :data-testid="`certificates-source-${surface.endpoint}-why`"
              :text="sourceHint(surface.view)"
              title="Certificate sources"
            >
              <div class="space-y-3 text-sm" :data-testid="`certificates-source-${surface.endpoint}-explained`">
                <p v-if="sourceSelectDisabledReason(surface.view) !== null" class="text-muted-foreground">
                  {{ sourceSelectDisabledReason(surface.view) }}
                </p>
                <section v-for="option in SOURCE_OPTIONS" :key="option.source" class="space-y-1">
                  <h4 class="font-medium">{{ option.label }}</h4>
                  <p>{{ SOURCE_DESCRIPTIONS[option.source] }}</p>
                  <p class="text-muted-foreground" :data-testid="`certificates-source-${surface.endpoint}-${option.source}-state`">
                    {{ sourceState(surface.view, option.source) }}
                  </p>
                  <RouterLink
                    v-if="option.source === 'provisioned'"
                    :to="documentationPageLocation(PROVISIONED_CERTIFICATES_DOCS)"
                    class="text-primary underline"
                  >Certificates from files on the machine</RouterLink>
                </section>
              </div>
            </InfoHint>
          </div>
          <p class="text-xs text-muted-foreground" :data-testid="`certificates-source-text-${surface.endpoint}`">
            {{ sourceText(surface.view) }}
          </p>
          <div class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
            <span class="text-muted-foreground">Names:</span>
            <span class="break-all" :data-testid="`certificates-names-${surface.endpoint}`">{{ namesOf(surface.view) }}</span>
            <span class="text-muted-foreground">Expires:</span>
            <span :data-testid="`certificates-expiry-${surface.endpoint}`">{{ formatDate(surface.view?.not_valid_after ?? null) }}</span>
            <span class="text-muted-foreground">Not named:</span>
            <span
              :class="surface.view && surface.view.uncovered_machine_addresses.length > 0 ? 'text-amber-600' : ''"
              :title="'Addresses of this machine the certificate does not name: a browser or API client dialling one of them is warned.'"
              :data-testid="`certificates-uncovered-${surface.endpoint}`"
            >{{ surface.view && surface.view.uncovered_machine_addresses.length > 0 ? surface.view.uncovered_machine_addresses.join(', ') : ABSENT }}</span>
            <span class="flex items-center gap-1 text-muted-foreground">
              Installer files:
              <InfoHint :text="SOURCE_PATHS_INFO" title="Installer files">
                <p class="text-sm">
                  {{ SOURCE_PATHS_INFO }}
                  <RouterLink
                    :to="documentationPageLocation(PROVISIONED_CERTIFICATES_DOCS)"
                    class="text-primary underline"
                  >Certificates from files on the machine</RouterLink>
                </p>
              </InfoHint>
            </span>
            <span :data-testid="`certificates-installer-files-${surface.endpoint}`">
              {{ surface.view?.provisioned_available ? 'Given at install' : ABSENT }}
            </span>
            <span class="text-muted-foreground">Last read:</span>
            <span :data-testid="`certificates-installer-read-${surface.endpoint}`">{{ formatDateTime(surface.view?.provisioned_files_read_at ?? null) }}</span>
            <span class="text-muted-foreground">Installer files changed:</span>
            <span
              :class="surface.view?.provisioned_files_not_in_use ? 'text-amber-600' : ''"
              :data-testid="`certificates-provisioned-changed-${surface.endpoint}`"
            >{{ provisionedChangeText(surface.view) }}</span>
          </div>
          <div class="flex justify-end">
            <span class="inline-flex items-center gap-1">
              <Button
                size="sm"
                variant="outline"
                :data-testid="`certificates-upload-${surface.endpoint}`"
                :disabled="!canChangeCertificates || view === null"
                @click="openUploadDialog(surface.endpoint)"
              >
                <Upload class="h-4 w-4 mr-2" />
                Upload certificate
              </Button>
              <InfoHint v-if="!canChangeCertificates" :text="ADMINISTRATORS_ONLY" />
            </span>
          </div>
        </div>
      </section>

      <!-- Issued certificates -->
      <section class="space-y-2" data-testid="certificates-issued">
        <div class="flex items-center justify-between gap-2">
          <h3 class="text-sm font-medium">Issued certificates</h3>
          <Button
            variant="outline"
            size="sm"
            data-testid="certificates-history-open"
            title="Every certificate stored, newest first, including revoked and expired ones"
            @click="historyDialogOpen = true"
          >
            <History class="h-4 w-4 mr-2" />
            History
          </Button>
        </div>
        <table class="w-full text-xs">
          <thead>
            <tr class="text-left text-muted-foreground">
              <th class="py-1 pr-2 font-normal">For</th>
              <th class="py-1 pr-2 font-normal">Issued by</th>
              <th class="py-1 pr-2 font-normal">Expires</th>
              <th class="py-1 font-normal">State</th>
            </tr>
          </thead>
          <tbody>
            <tr v-if="issued.length === 0">
              <td colspan="4" class="py-1 text-muted-foreground" data-testid="certificates-issued-empty">
                {{ view === null ? ABSENT : 'No certificate is in use yet.' }}
              </td>
            </tr>
            <tr v-for="(certificate, index) in issued" :key="index" data-testid="certificates-issued-row">
              <td class="py-1 pr-2">{{ certificateFor(certificate) }}</td>
              <td class="py-1 pr-2">{{ issuedBy(certificate) }}</td>
              <td class="py-1 pr-2">{{ formatDate(certificate.not_valid_after) }}</td>
              <td class="py-1" :class="certificate.state === 'expiring' ? 'text-amber-600' : ''" data-testid="certificates-issued-state">
                {{ certificate.state_detail }}
              </td>
            </tr>
          </tbody>
        </table>
      </section>

      <!-- Rotation progress -->
      <section class="space-y-1" data-testid="certificates-rotation">
        <h3 class="text-sm font-medium">Rotation progress</h3>
        <p class="text-xs" data-testid="certificates-rotation-summary">
          {{ view?.rotation.summary ?? ABSENT }}
        </p>
      </section>

      <!-- The operator's own trusted certificate authorities: what this control plane
           trusts on its own outbound connections, from the folder the operator fills.
           Read-only, and loaded at start: a change needs a restart (issue #350,
           decision E11). -->
      <section class="space-y-2" data-testid="certificates-trusted-authorities">
        <h3 class="flex items-center gap-1 text-sm font-medium">
          Trusted certificate authorities
          <InfoHint
            title="Trusted certificate authorities"
            :text="TRUSTED_AUTHORITIES_INFO"
            data-testid="certificates-trusted-authorities-info"
          />
        </h3>
        <!-- Not answered yet is a spinner, never a value or an absence marker. -->
        <Loader2
          v-if="!answered"
          class="h-3.5 w-3.5 animate-spin text-muted-foreground"
          aria-label="Loading"
          data-testid="certificates-trusted-authorities-loading"
        />
        <!-- The read failed: the message above the card's parts says why. -->
        <p
          v-else-if="trustedAuthorities === null"
          class="text-xs text-muted-foreground"
          data-testid="certificates-trusted-authorities-absent"
        >{{ ABSENT }}</p>
        <template v-else>
          <!-- A folder that is not mounted is a mount problem, a fact of its own and
               never an empty folder. -->
          <p
            v-if="!trustedAuthorities?.folder_present"
            class="text-xs text-amber-600"
            data-testid="certificates-trusted-authorities-not-mounted"
          >The folder is not mounted into the control plane.</p>
          <p
            v-if="trustedAuthorities?.restart_required"
            class="text-xs text-amber-600"
            data-testid="certificates-trusted-authorities-restart"
          >{{ TRUSTED_AUTHORITIES_RESTART }}</p>
          <table class="w-full text-xs">
            <thead>
              <tr class="text-left text-muted-foreground">
                <th class="py-1 pr-2 font-normal">File</th>
                <th class="py-1 pr-2 font-normal">Subject</th>
                <th class="py-1 pr-2 font-normal">Expires</th>
                <th class="py-1 font-normal">State</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="trustedAuthorities?.certificate_authorities.length === 0">
                <td
                  colspan="4"
                  class="py-1 text-muted-foreground"
                  data-testid="certificates-trusted-authorities-empty"
                  :title="trustedAuthorities?.folder_present ? EMPTY_TRUSTED_AUTHORITIES_TITLE : undefined"
                >{{ trustedAuthorities?.folder_present ? EMPTY_TRUSTED_AUTHORITIES : ABSENT }}</td>
              </tr>
              <tr
                v-for="(authority, index) in trustedAuthorities?.certificate_authorities"
                :key="index"
                data-testid="certificates-trusted-authority-row"
              >
                <td class="py-1 pr-2 break-all" data-testid="certificates-trusted-authority-file">{{ trustedAuthorityFileLabel(authority) }}</td>
                <td class="py-1 pr-2">
                  <span class="break-all" data-testid="certificates-trusted-authority-subject">{{ authority.subject }}</span>
                  <!-- A certificate that is not an authority: a leaf the operator put
                       in the folder, shown as the leaf it is. -->
                  <span
                    v-if="!authority.is_certificate_authority"
                    class="ml-1 text-amber-600"
                    title="This certificate is not a certificate authority. It is a leaf certificate."
                    data-testid="certificates-trusted-authority-not-ca"
                  >not a certificate authority</span>
                </td>
                <td
                  class="py-1 pr-2"
                  :class="authority.expired ? 'text-amber-600' : ''"
                  data-testid="certificates-trusted-authority-expiry"
                >{{ trustedAuthorityExpiry(authority) }}</td>
                <td
                  class="py-1"
                  :class="authority.state === 'loaded' ? '' : 'text-amber-600'"
                  data-testid="certificates-trusted-authority-state"
                >{{ TRUSTED_AUTHORITY_STATE_LABELS[authority.state] }}</td>
              </tr>
            </tbody>
          </table>
          <!-- The files the control plane cannot use, with the reason and the report
               the start wrote; a problem that appeared after the start carries no
               report yet. -->
          <div
            v-if="(trustedAuthorities?.unusable_files.length ?? 0) > 0"
            class="space-y-1"
            data-testid="certificates-trusted-authorities-unusable"
          >
            <h4 class="text-xs font-medium text-muted-foreground">Files the control plane cannot use</h4>
            <ul class="space-y-1">
              <li
                v-for="(file, index) in trustedAuthorities?.unusable_files"
                :key="index"
                class="space-y-0.5"
                data-testid="certificates-trusted-authority-unusable-row"
              >
                <p class="select-text break-words text-amber-600">{{ file.reason }}</p>
                <p class="text-xs" data-testid="certificates-trusted-authority-unusable-report">
                  Error report ID:
                  <ShortUuid
                    v-if="file.error_report_id !== null"
                    :uuid="file.error_report_id"
                    :to="errorReportDetailPath(file.error_report_id)"
                    :link-title="`Error report ${file.error_report_id}: an error report was generated for this file; open it, or copy the id and send it to support`"
                  />
                  <span
                    v-else
                    class="font-mono"
                    title="This problem appeared after the control plane started. The next start writes the error report."
                  >N/A</span>
                </p>
              </li>
            </ul>
          </div>
        </template>
      </section>
    </CardContent>
  </Card>

  <IssuedCertificatesHistoryDialog v-model:open="historyDialogOpen" />

  <!-- Rotate the root CA -->
  <Dialog v-model:open="rotateDialogOpen">
    <DialogContent>
      <DialogHeader>
        <DialogTitle>Rotate Root CA?</DialogTitle>
        <DialogDescription>
          A new root CA signs every certificate from now on. The current one stays trusted
          until every inference node and every part of the control plane uses the new one.
        </DialogDescription>
      </DialogHeader>
      <div class="space-y-2 rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-sm">
        <p>Inference nodes renew their certificates at once, while they are connected.</p>
        <p>
          An inference node that stays offline until the rotation is complete cannot
          connect when it returns: it needs a new install command from Servers, Add
          Inference Node.
        </p>
        <p>
          Browsers warn about this control plane until the new root CA is installed in
          them; it downloads when you confirm. Verify its fingerprint through a trusted
          channel before installing it.
        </p>
      </div>
      <div class="space-y-1">
        <Label for="rotate-root-password">Your password, to confirm</Label>
        <Input id="rotate-root-password" v-model="password" type="password" autocomplete="current-password" data-testid="certificates-password" />
        <p class="text-xs text-muted-foreground">{{ PASSWORD_HINT }}</p>
      </div>
      <ApiFailureMessage
        v-if="actionError !== null"
        :failure="actionError"
        data-testid="certificates-rotate-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <DialogFooter>
        <Button variant="outline" :disabled="busy" @click="rotateDialogOpen = false">Cancel</Button>
        <Button variant="destructive" data-testid="certificates-rotate-confirm" :disabled="busy" @click="confirmRotate">
          <Loader2 v-if="busy" class="h-4 w-4 mr-2 animate-spin" />
          Rotate Root CA
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>

  <!-- Upload a certificate -->
  <Dialog v-model:open="uploadDialogOpen">
    <DialogContent>
      <DialogHeader>
        <DialogTitle>Upload a certificate for {{ uploadEndpoint ? SURFACE_TITLES[uploadEndpoint] : '' }}</DialogTitle>
        <DialogDescription>
          The certificate must name every address clients use, including this one, and
          stay valid for at least 7 more days. The control plane cannot renew it; it
          warns 30 and 7 days before it expires.
        </DialogDescription>
      </DialogHeader>
      <p :class="takeoverClass(uploadEndpoint)" data-testid="certificates-upload-takeover">
        {{ takeoverText(uploadEndpoint) }}
      </p>
      <div class="space-y-1">
        <Label for="certificate-chain-pem">Certificate chain (PEM: the certificate, then its intermediates and root)</Label>
        <Textarea id="certificate-chain-pem" v-model="uploadChain" data-testid="certificates-upload-chain" rows="5" class="font-mono text-xs" />
      </div>
      <div class="space-y-1">
        <Label for="certificate-key-pem">Private key (PEM, without a passphrase)</Label>
        <Textarea id="certificate-key-pem" v-model="uploadKey" data-testid="certificates-upload-key" rows="4" class="font-mono text-xs" />
      </div>
      <div class="space-y-1">
        <Label for="upload-certificate-password">Your password, to confirm</Label>
        <Input id="upload-certificate-password" v-model="password" type="password" autocomplete="current-password" data-testid="certificates-password" />
        <p class="text-xs text-muted-foreground">{{ PASSWORD_HINT }}</p>
      </div>
      <ApiFailureMessage
        v-if="actionError !== null"
        :failure="actionError"
        data-testid="certificates-upload-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <DialogFooter>
        <Button variant="outline" :disabled="busy" @click="uploadDialogOpen = false">Cancel</Button>
        <Button data-testid="certificates-upload-confirm" :disabled="busy || !uploadChain.trim() || !uploadKey.trim()" @click="confirmUpload">
          <Loader2 v-if="busy" class="h-4 w-4 mr-2 animate-spin" />
          Upload and use
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>

  <!-- Edit the additional names -->
  <Dialog v-model:open="namesDialogOpen">
    <DialogContent>
      <DialogHeader>
        <DialogTitle>Edit additional names</DialogTitle>
        <DialogDescription>
          DNS names and IP addresses browsers, API clients and inference nodes use to reach
          this control plane, beyond each machine's own addresses and the control-plane
          address for inference nodes. One per line. The certificates from this control
          plane's root name them within 30 seconds.
        </DialogDescription>
      </DialogHeader>
      <div class="space-y-1">
        <Label for="certificate-additional-names">Names (for example cp.example.com or 192.0.2.10)</Label>
        <Textarea id="certificate-additional-names" v-model="namesText" data-testid="certificates-names-input" rows="5" class="font-mono text-xs" />
      </div>
      <ApiFailureMessage
        v-if="actionError !== null"
        :failure="actionError"
        data-testid="certificates-names-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <DialogFooter>
        <Button variant="outline" :disabled="busy" @click="namesDialogOpen = false">Cancel</Button>
        <Button data-testid="certificates-names-confirm" :disabled="busy" @click="confirmNames">
          <Loader2 v-if="busy" class="h-4 w-4 mr-2 animate-spin" />
          Save names
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>

  <!-- Change the certificate source -->
  <Dialog v-model:open="sourceDialogOpen">
    <DialogContent>
      <DialogHeader>
        <DialogTitle>Use {{ pendingSource ? CERTIFICATE_SOURCE_LABELS[pendingSource.source] : '' }} for {{ pendingSource ? SURFACE_TITLES[pendingSource.endpoint] : '' }}?</DialogTitle>
        <DialogDescription>{{ pendingSource ? SOURCE_CONFIRMATIONS[pendingSource.source] : '' }}</DialogDescription>
      </DialogHeader>
      <p :class="takeoverClass(pendingSource?.endpoint ?? null)" data-testid="certificates-source-takeover">
        {{ takeoverText(pendingSource?.endpoint ?? null) }}
      </p>
      <div class="space-y-1">
        <Label for="certificate-source-password">Your password, to confirm</Label>
        <Input id="certificate-source-password" v-model="password" type="password" autocomplete="current-password" data-testid="certificates-password" />
        <p class="text-xs text-muted-foreground">{{ PASSWORD_HINT }}</p>
      </div>
      <ApiFailureMessage
        v-if="actionError !== null"
        :failure="actionError"
        data-testid="certificates-source-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <DialogFooter>
        <Button variant="outline" :disabled="busy" @click="sourceDialogOpen = false">Cancel</Button>
        <Button data-testid="certificates-source-confirm" :disabled="busy" @click="confirmSource">
          <Loader2 v-if="busy" class="h-4 w-4 mr-2 animate-spin" />
          Use it
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { toast } from 'vue-sonner'
import { BookOpen, Copy, Download, History, Loader2, Pencil, RotateCw, ShieldCheck, Upload } from 'lucide-vue-next'
import { documentationPageLocation } from '@/composables/useDocumentation'
import { ConfigPageSectionIds } from '@/constants/configPageSections'
import { useAuthStore } from '@/stores/auth'
import { copyToClipboard } from '@/utils/clipboard'
import { downloadTextFile } from '@/utils/downloadTextFile'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import { errorReportDetailPath } from '@/utils/errorReports'
import { apiFailureWithDiagnosticsOf, showFailureToast, type ApiFailure } from '@/utils/error'
import {
  getCertificates,
  getRootCertificatePem,
  rotateRootCertificate,
  setAdditionalCertificateNames,
  setCertificateSource,
  setMinimumTlsVersion,
  uploadCertificate,
  type CertificateSource,
  type CertificatesView,
  type EdgePort,
  type MinimumTlsVersion,
  type PortMinimumTlsVersion,
  type PublicCertificateView,
  type Surface,
  type TrustedCertificateAuthorityState,
  type TrustedCertificateAuthorityView,
} from '@/utils/certificateCommands'
import { CERTIFICATE_SOURCE_LABELS, certificateFor, issuedBy } from '@/utils/issuedCertificateLabels'
import IssuedCertificatesHistoryDialog from '@/components/IssuedCertificatesHistoryDialog.vue'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

/** The absence marker: nothing to show. */
const ABSENT = 'N/A'
const BROWSER_TRUST_DOCS = 'guides/certificates-and-network/browser-certificate-trust'
const ADMINISTRATORS_ONLY =
  'Changing certificates needs the permission certificates:write (the Administrator role).'
/** The guide that says where the installer keeps certificate files and how to give it
 * others. The card names no path, variable or command of the installer: they live in
 * that guide alone, which a Go test (ctl/internal/controlplane) checks against the
 * installer's own layout, so a moved folder cannot leave stale text on this card. */
const PROVISIONED_CERTIFICATES_DOCS = 'guides/certificates-and-network/provisioned-certificates'
const SOURCE_PATHS_INFO =
  'The certificate files given when the control plane was installed, which it keeps a copy of and follows. Where they are kept, and how to give other files:'
const PASSWORD_HINT =
  'An account that signs in with single sign-on leaves this empty; it needs a sign-in within the last 10 minutes instead.'
const TAKEOVER_WARNING =
  "The installer's certificate files will no longer be used: renewals your provisioner writes to this machine will be ignored until you switch back to Installer files."

const ADDITIONAL_NAMES_INFO =
  "Added to the certificates from this control plane's root: the control plane port, and the inference port, where the inference API and inference nodes connect. An inference node's install command must use an address the certificate names. An uploaded or installer certificate must name them itself."

const MINIMUM_TLS_INFO =
  'The lowest TLS version each port accepts. TLS 1.2 (the default) lets reverse proxies and older clients that cannot speak TLS 1.3 connect; every client that can still uses TLS 1.3. TLS 1.3 only refuses the others. Inference nodes always use TLS 1.3. Takes effect within 30 seconds.'

const TRUSTED_AUTHORITIES_INFO =
  "The control plane reads your own certificate authorities from /etc/onprem-ai/trusted-certificate-authorities/ on the control plane's machine. Each machine has its own folder. Every .pem or .crt file in it is read, and each file may hold several certificates. The control plane trusts them in addition to the system's, for its own outbound connections: for example an identity provider for single sign-on, or a git server for catalogs. The image downloads on this machine use the folder too. This list shows the control plane's machine only. An inference node machine reads its own folder: run sudo onprem-ai-node doctor on it to see its list. A browser trusts its own computer's store. A change needs a restart: run sudo onprem-ai-ctl restart on the control plane's machine to apply it."

/** The state in words, from the control plane's field: what this control plane
 * loaded at start against what the folder holds now. */
const TRUSTED_AUTHORITY_STATE_LABELS: Record<TrustedCertificateAuthorityState, string> = {
  loaded: 'Trusted',
  added_since_start: 'Added, restart to apply',
  removed_since_start: 'Removed, restart to apply',
}

const TRUSTED_AUTHORITIES_RESTART =
  "The folder changed since this control plane started. Run sudo onprem-ai-ctl restart on the control plane's machine to apply it."

const EMPTY_TRUSTED_AUTHORITIES = 'The folder holds no certificate authority.'
const EMPTY_TRUSTED_AUTHORITIES_TITLE = "The control plane trusts the system's certificate authorities only."
const EDGE_PORTS: EdgePort[] = ['inference_port', 'control_plane_port']
const PORT_TITLES: Record<EdgePort, string> = {
  inference_port: 'Inference port (inference API, inference nodes)',
  control_plane_port: 'Control plane port (UI, API, MCP)',
}
const TLS_OPTIONS: { version: MinimumTlsVersion; label: string }[] = [
  { version: '1.2', label: 'TLS 1.2' },
  { version: '1.3', label: 'TLS 1.3 only' },
]

const SURFACE_TITLES: Record<Surface, string> = {
  'edge-control-plane': 'Control plane (UI, API, MCP)',
  'edge-inference-api': 'Inference port (inference API, inference nodes)',
}
const SOURCE_OPTIONS: { source: CertificateSource; label: string }[] = [
  { source: 'issued', label: 'Built-in' },
  { source: 'uploaded', label: 'Uploaded' },
  { source: 'provisioned', label: 'Installer files' },
]
const SOURCE_CONFIRMATIONS: Record<CertificateSource, string> = {
  issued: "Browsers and API clients get the certificate from this control plane's root CA, which they trust once the root CA is installed in them.",
  uploaded: 'Browsers and API clients get the certificate you uploaded last.',
  provisioned: "The control plane reads the installer's certificate files now, checks them, and follows them from then on.",
}

const authStore = useAuthStore()
const canChangeCertificates = computed(() => authStore.can('certificates:write'))

const view = ref<CertificatesView | null>(null)
const loadError = ref<ApiFailure | null>(null)
/** True once the control plane answered the first read, either way: until then the
 * minimum TLS versions show a spinner, never a value. */
const answered = ref(false)
const minimumTlsError = ref<ApiFailure | null>(null)
const busy = ref(false)
const actionError = ref<ApiFailure | null>(null)
const password = ref('')

const rotateDialogOpen = ref(false)
const uploadDialogOpen = ref(false)
const uploadEndpoint = ref<Surface | null>(null)
const uploadChain = ref('')
const uploadKey = ref('')
const namesDialogOpen = ref(false)
const namesText = ref('')
const sourceDialogOpen = ref(false)
const historyDialogOpen = ref(false)
const pendingSource = ref<{ endpoint: Surface; source: CertificateSource } | null>(null)

const SURFACES: Surface[] = ['edge-control-plane', 'edge-inference-api']
const surfaces = computed(() =>
  SURFACES.map((endpoint) => ({
    endpoint,
    view: view.value?.public_certificates.find((surface) => surface.endpoint === endpoint) ?? null,
  })),
)
const issued = computed(() => view.value?.issued_certificates ?? [])
const additionalNamesText = computed(() => {
  const names = view.value?.additional_certificate_names ?? []
  return names.length === 0 ? ABSENT : names.join(', ')
})

/** The operator's own trusted certificate authorities, read-only; null before the
 * first answer and when the read failed. */
const trustedAuthorities = computed(() => view.value?.trusted_certificate_authorities ?? null)

/** A file that holds several certificates shows each certificate's place in it. The
 * count of a file's entries in the list the control plane sent decides which files
 * those are; the place itself is the control plane's `position_in_file`. */
const trustedAuthorityCountPerFile = computed(() => {
  const counts = new Map<string, number>()
  for (const authority of trustedAuthorities.value?.certificate_authorities ?? []) {
    counts.set(authority.file_name, (counts.get(authority.file_name) ?? 0) + 1)
  }
  return counts
})

function trustedAuthorityFileLabel(authority: TrustedCertificateAuthorityView): string {
  return (trustedAuthorityCountPerFile.value.get(authority.file_name) ?? 0) > 1
    ? `${authority.file_name} (${authority.position_in_file})`
    : authority.file_name
}

/** The control plane says whether a certificate is expired; the card only puts its
 * date next to the word. */
function trustedAuthorityExpiry(authority: TrustedCertificateAuthorityView): string {
  return authority.expired ? `Expired ${formatDate(authority.not_valid_after)}` : formatDate(authority.not_valid_after)
}

const canRotate = computed(() => canChangeCertificates.value && view.value !== null && !view.value.rotation.in_progress)
const rotateDisabledReason = computed(() => {
  if (!canChangeCertificates.value) return ADMINISTRATORS_ONLY
  if (view.value === null) return 'The certificates could not be read; the message above says why.'
  return 'A rotation is in progress: rotate again once Rotation progress reads No rotation in progress.'
})

function sourceDisabledReason(surface: PublicCertificateView | null, source: CertificateSource): string | null {
  if (!canChangeCertificates.value) return ADMINISTRATORS_ONLY
  if (surface === null) return 'The certificates could not be read; the message above says why.'
  if (surface.certificate_source === source) return null
  if (source === 'uploaded' && !surface.uploaded_available) {
    return 'No uploaded certificate is stored. Use Upload certificate below.'
  }
  if (source === 'provisioned' && !surface.provisioned_available) {
    return 'This control plane was installed without certificate files. The guide below says how to give it some.'
  }
  return null
}

/** Why the whole dropdown is disabled: no permission, or nothing read to change. */
function sourceSelectDisabledReason(surface: PublicCertificateView | null): string | null {
  if (!canChangeCertificates.value) return ADMINISTRATORS_ONLY
  if (surface === null) return 'The certificates could not be read; the message above says why.'
  return null
}

/** A source's line in the dropdown: its name, and for one that cannot be chosen
 * the reason in short (the hint beside the dropdown has it in full). */
const SOURCE_UNAVAILABLE_SHORT: Partial<Record<CertificateSource, string>> = {
  uploaded: 'none stored',
  provisioned: 'not set at install',
}
function sourceOptionLabel(
  surface: PublicCertificateView | null,
  option: { source: CertificateSource; label: string },
): string {
  if (surface === null || sourceSelectDisabledReason(surface) !== null) return option.label
  const short = SOURCE_UNAVAILABLE_SHORT[option.source]
  return sourceDisabledReason(surface, option.source) !== null && short
    ? `${option.label} (${short})`
    : option.label
}

/** What the info icon beside the dropdown is announced as; its dialog explains each
 * source in its own part. */
function sourceHint(surface: PublicCertificateView | null): string {
  return sourceSelectDisabledReason(surface) ?? 'The certificate sources: what each is, and which can be chosen'
}

/** What each certificate source is, one sentence each, in the sources dialog. */
const SOURCE_DESCRIPTIONS: Record<CertificateSource, string> = {
  issued: "A certificate from this control plane's own root CA. Browsers and API clients trust it once the root CA is installed in them.",
  uploaded: "A certificate from your company's or a public certificate authority, uploaded below.",
  provisioned: 'Certificate files on the machine, given when the control plane was installed. The control plane follows their renewals.',
}

/** A source's state in the sources dialog: in use, can be chosen, or why not. */
function sourceState(surface: PublicCertificateView | null, source: CertificateSource): string {
  if (surface === null) return ABSENT
  if (surface.certificate_source === source) return 'In use.'
  const reason = sourceDisabledReason(surface, source)
  if (reason !== null) return `Not available: ${reason}`
  return 'Can be chosen in the dropdown.'
}

function onSourceChange(endpoint: Surface, event: Event): void {
  const select = event.target as HTMLSelectElement
  const chosen = select.value as CertificateSource
  // The dropdown keeps showing the source in use until the change is confirmed and
  // the control plane answers; a cancelled confirmation changes nothing.
  select.value = surfaces.value.find((surface) => surface.endpoint === endpoint)?.view?.certificate_source ?? ''
  chooseSource(endpoint, chosen)
}

function sourceText(surface: PublicCertificateView | null): string {
  if (surface === null) return ABSENT
  if (surface.certificate_source === 'provisioned') {
    return `Managed by the installer: this certificate follows the files given at install, last read ${formatDateTime(surface.provisioned_files_read_at)}.`
  }
  if (surface.certificate_source === 'uploaded') {
    return 'Your uploaded certificate. The control plane cannot renew it: upload a renewed one before it expires.'
  }
  return "From this control plane's root CA, renewed automatically."
}

function namesOf(surface: PublicCertificateView | null): string {
  if (surface === null || surface.subject_alternative_names.length === 0) return ABSENT
  return surface.subject_alternative_names.join(', ')
}

function provisionedChangeText(surface: PublicCertificateView | null): string {
  if (surface === null || !surface.provisioned_files_not_in_use) return ABSENT
  return `Changed on ${formatDateTime(surface.provisioned_files_read_at)} and not in use. Choose Installer files to use them.`
}

function takeoverText(endpoint: Surface | null): string {
  return leavesInstallerFiles(endpoint)
    ? TAKEOVER_WARNING
    : "The installer's certificate files are not in use for this now, so this changes nothing for them."
}

function takeoverClass(endpoint: Surface | null): string {
  return leavesInstallerFiles(endpoint)
    ? 'rounded border border-amber-500/30 bg-amber-500/10 p-2 text-xs'
    : 'text-xs text-muted-foreground'
}

function leavesInstallerFiles(endpoint: Surface | null): boolean {
  if (endpoint === null) return false
  return surfaces.value.find((surface) => surface.endpoint === endpoint)?.view?.certificate_source === 'provisioned'
}

function formatDate(value: string | null): string {
  return value === null ? ABSENT : new Date(value).toLocaleDateString()
}

function formatDateTime(value: string | null): string {
  return value === null ? ABSENT : new Date(value).toLocaleString()
}

async function load(): Promise<void> {
  try {
    view.value = await getCertificates()
    loadError.value = null
  } catch (error: unknown) {
    view.value = null
    loadError.value = apiFailureWithDiagnosticsOf(error, 'The certificates could not be read')
  } finally {
    answered.value = true
  }
}

/** Copy the root CA's PEM text, read from the same address Download Root CA saves. */
async function copyRootCertificate(): Promise<void> {
  const failureTitle = 'The root CA could not be copied'
  try {
    await copyToClipboard(await getRootCertificatePem(), 'Root CA copied')
  } catch (error) {
    showFailureToast(failureTitle, error, failureTitle)
  }
}

function minimumTlsOf(port: EdgePort): PortMinimumTlsVersion | null {
  return view.value?.minimum_tls_versions.find((entry) => entry.port === port) ?? null
}

function minimumTlsDisabledReason(port: EdgePort): string | null {
  if (!canChangeCertificates.value) return ADMINISTRATORS_ONLY
  const current = minimumTlsOf(port)
  if (current === null) return 'The certificates could not be read; the message above says why.'
  if (current.source === 'deployment') {
    return `Set by the deployment (${current.deployment_variable}=${current.minimum_tls_version} in config.env); change it there, then run sudo onprem-ai-ctl config apply.`
  }
  return null
}

async function chooseMinimumTls(port: EdgePort, version: MinimumTlsVersion): Promise<void> {
  if (minimumTlsOf(port)?.minimum_tls_version === version) return
  busy.value = true
  minimumTlsError.value = null
  const failureTitle = 'The minimum TLS version was not saved'
  try {
    const answer = await setMinimumTlsVersion(port, version)
    toast.success(answer.message)
    await load()
  } catch (error: unknown) {
    minimumTlsError.value = apiFailureWithDiagnosticsOf(error, failureTitle)
    showFailureToast(failureTitle, error, failureTitle)
  } finally {
    busy.value = false
  }
}

function resetDialog(): void {
  password.value = ''
  actionError.value = null
}

function openRotateDialog(): void {
  resetDialog()
  rotateDialogOpen.value = true
}

function openUploadDialog(endpoint: Surface): void {
  resetDialog()
  uploadEndpoint.value = endpoint
  uploadChain.value = ''
  uploadKey.value = ''
  uploadDialogOpen.value = true
}

function openNamesDialog(): void {
  resetDialog()
  namesText.value = (view.value?.additional_certificate_names ?? []).join('\n')
  namesDialogOpen.value = true
}

async function confirmNames(): Promise<void> {
  await runAction(async () => {
    // The lines as typed; the control plane validates, normalizes and deduplicates.
    const answer = await setAdditionalCertificateNames(namesText.value.split('\n'))
    namesDialogOpen.value = false
    toast.success(answer.message)
  }, 'The names were not saved')
}

function chooseSource(endpoint: Surface, source: CertificateSource): void {
  const current = surfaces.value.find((surface) => surface.endpoint === endpoint)?.view
  if (current?.certificate_source === source) return
  resetDialog()
  pendingSource.value = { endpoint, source }
  sourceDialogOpen.value = true
}

function passwordOrNull(): string | null {
  return password.value === '' ? null : password.value
}

async function runAction(action: () => Promise<void>, failureTitle: string): Promise<void> {
  busy.value = true
  actionError.value = null
  try {
    await action()
    await load()
  } catch (error: unknown) {
    // The control plane's own reason, complete and selectable in the dialog; an
    // unexpected failure also gets the toast with its error report.
    actionError.value = apiFailureWithDiagnosticsOf(error, failureTitle)
    showFailureToast(failureTitle, error, failureTitle)
  } finally {
    busy.value = false
  }
}

async function confirmRotate(): Promise<void> {
  await runAction(async () => {
    const rotated = await rotateRootCertificate(passwordOrNull())
    rotateDialogOpen.value = false
    downloadTextFile(rotated.certificate_pem, rotated.root.download_filename, 'application/x-pem-file')
    toast.success(`Root CA rotated; the new one was downloaded: ${rotated.root.common_name}`)
  }, 'The root CA was not rotated')
}

async function confirmUpload(): Promise<void> {
  const endpoint = uploadEndpoint.value
  if (endpoint === null) return
  await runAction(async () => {
    const answer = await uploadCertificate({
      endpoint,
      certificate_chain_pem: uploadChain.value,
      private_key_pem: uploadKey.value,
      password: passwordOrNull(),
    })
    uploadDialogOpen.value = false
    toast.success(answer.message)
  }, 'The certificate was not uploaded')
}

async function confirmSource(): Promise<void> {
  const pending = pendingSource.value
  if (pending === null) return
  await runAction(async () => {
    const answer = await setCertificateSource({
      endpoint: pending.endpoint,
      certificate_source: pending.source,
      password: passwordOrNull(),
    })
    sourceDialogOpen.value = false
    toast.success(answer.message)
  }, 'The certificate source was not changed')
}

onMounted(load)

defineExpose({ load })
</script>
