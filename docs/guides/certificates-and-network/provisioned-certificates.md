---
title: Certificates from files on the machine
order: 31
description: Hand the control plane a certificate your provisioner manages as files, how renewals are followed, and how to take over from the Configuration page.
---

## When to use it

When a provisioner (Ansible, cloud-init, Terraform, a Vault agent, cert-manager on the host) already puts a certificate for this machine on its disk and renews it there, the control plane can use it for the user interface and the inference API, and keep following it. Without files, the control plane uses certificates from its own root CA (see **Trusting the control plane in your browser**), or one you upload on the Configuration page.

One certificate serves both: the control plane (port 3443) and the inference port (443), where the inference API and inference nodes connect. Inference nodes accept it when it names the addresses in their install command and comes from a certificate authority the machine trusts. A control plane on several machines presents this one certificate on every machine.

## What the files hold

- The certificate file: your server certificate, followed by its intermediate certificates, and the root unless it is a public certificate authority's (the usual `fullchain.pem`), PEM.
- The key file: the certificate's private key, PEM, without a passphrase. ECDSA P-256 or P-384, or RSA of 2048 bits or more.

The certificate must name every address clients and inference nodes use, as IP addresses for the addresses they dial by IP, including the address inference nodes use for each control-plane machine when it is chosen (the setting `NODE_CONNECT_ADDRESS`) and the addresses in every inference node's install command, and stay valid for at least 7 more days. A machine's own network address, which the control plane detects when no address is chosen for that machine, is not required: a certificate that does not name it is accepted with a warning that names the machine and says inference nodes cannot connect to it through this certificate. An inference node checks it against the certificate authorities its machine trusts: a public certificate authority's certificate works as it is; one from your company's certificate authority needs that root installed on the inference node's machine.

## Switching an installed platform to your company's certificate

These steps change the web UI and the inference API together. Inference nodes stay connected in this order.

1. On every inference node's machine, add your company's root certificate. Skip this when the machine's trust store has it, or when the certificate is a public one.

   ```sh
   sudo install -D -m 0644 root-ca.pem /etc/onprem-ai/trusted-certificate-authorities/company-root-ca.pem
   sudo systemctl restart onprem-ai-inference-node
   ```

   The models keep running, and the inference node connects again within seconds. The platform's own root certificate stays as it is.

2. On the control plane's machine, put the certificate file and the key file in place. The order in the certificate file is: server, intermediates, root.

   ```sh
   sudo mkdir -p /etc/pki/onprem-ai
   cat server.pem intermediate-ca.pem root-ca.pem | sudo tee /etc/pki/onprem-ai/fullchain.pem >/dev/null
   sudo install -m 0400 server-key.pem /etc/pki/onprem-ai/privkey.pem
   ```

3. Name them in `/etc/onprem-ai/control-plane/config.env` and apply it. The command checks the files first and says what is wrong with them. The control plane is away for about a minute.

   ```sh
   printf '%s\n' TLS_CERTIFICATE_FILE=/etc/pki/onprem-ai/fullchain.pem TLS_PRIVATE_KEY_FILE=/etc/pki/onprem-ai/privkey.pem | sudo tee -a /etc/onprem-ai/control-plane/config.env
   sudo onprem-ai-ctl config apply
   ```

4. Check on the **Servers** page (over MCP: `inference_nodes_read`, operation `overview`) that every inference node is connected. One that does not trust the certificate shows **Connection degraded** within 2 minutes, with what to do.

## Installing with them

Name the two files as options of the install:

```sh
curl -fsSL https://get.onprem.ai/control-plane | sh -s -- \
  --tls-certificate-file /etc/pki/onprem-ai/fullchain.pem --tls-private-key-file /etc/pki/onprem-ai/privkey.pem
```

A new install writes them as `TLS_CERTIFICATE_FILE` and `TLS_PRIVATE_KEY_FILE` into `/etc/onprem-ai/control-plane/config.env`. The settings carry paths, never the content of the files. On a machine where the control plane is installed, set the two in `config.env`, then run `sudo onprem-ai-ctl config apply`. It hands over the files the same way.

A machine that was installed before `config.env` existed has no such file, and its settings are in the generated files. From the moment `config.env` exists, it is the only source of the settings: a setting that it does not name gets its default. So when you create the file on such a machine, write into it every setting in effect that you want to keep. `sudo onprem-ai-ctl config show` lists them.

The installer:

1. copies the two files into the control plane's data folder, `tls/certificate.pem` and `tls/private-key.pem` (on Linux `/var/lib/onprem-ai/control-plane/tls/`), owned by the control plane's user (uid 1000), mode 0400, in a folder mode 0700, and records the two paths it was given in `tls/source-paths.env`;
2. checks them the way an upload is checked, before the control plane starts serving. A certificate it cannot use stops the install with the reason and the fix, for example a key that does not belong to the certificate or an address the certificate does not name, so the control plane never starts on another certificate in place of yours.

### Behind a router or a DNS name

A machine reached through a router or a DNS name, with a certificate for that name (a wildcard such as `*.example.com`), has its own private network address, which no public certificate names. Name the address inference nodes use when you install:

```sh
curl -fsSL https://get.onprem.ai/control-plane | sh -s -- \
  --tls-certificate-file /etc/pki/onprem-ai/fullchain.pem --tls-private-key-file /etc/pki/onprem-ai/privkey.pem \
  --api-address platform.example.com --node-connect-address platform.example.com
```

Each address is a host name or an IP address, without `https://` and without a port. API clients use `--api-address`, and inference nodes connect to this machine at `--node-connect-address`: the install checks that the certificate names it, and every inference node's install command names it. Both are settings of `config.env` afterwards, `API_ADDRESS` and `NODE_CONNECT_ADDRESS`; for another port than 443, set `API_HTTPS_PORT` (`--api-https-port` at the install).

Every run of `sudo onprem-ai-ctl install` on a machine whose `config.env` names the files copies them again: running the install again is one way to hand over a renewed certificate. `config apply` and a start copy them only when `config.env` names other paths than before. On a machine whose `config.env` names none, `tls/` stays as it is.

## Renewals

The control plane reads `tls/` every 30 seconds and takes a changed certificate into use within a minute, checked first. A provisioner that renews on the machine can therefore write straight into `tls/`, keeping the owner (uid 1000) and the mode (0400), for example by writing a new file and renaming it over the old one. Write that new file inside `tls/` itself: on a machine with SELinux, a file moved in from another folder keeps that folder's label, and the control plane cannot read it (`sudo restorecon -RF /var/lib/onprem-ai/control-plane/tls` repairs it). A renewed certificate the control plane cannot use is not taken: the last good one stays in service, and the reason is in the log of the `edge-certificate-writer` service (`docker compose --project-name onprem-ai-control-plane logs edge-certificate-writer`), including "The control plane cannot read ..." when a file has the wrong owner or mode.

The control plane cannot renew the certificate itself. It raises an alert 30 days before it expires and again at 7 days.

## On the Configuration page

Under **Configuration → Security → Certificates, Public certificate**, the **Certificate source** of both surfaces reads **Installer files**: "Managed by the installer: this certificate follows the files given at install", with when they were last read. The page shows the source, not the files: to use other files, name them in `config.env` and run `sudo onprem-ai-ctl config apply`, as in "Installing with them" above. The info icon beside **Certificate source** explains each source and links to this guide.

**Taking over:** choosing **Built-in** or **Uploaded** stops using the installer's files for that surface. Renewals your provisioner writes are then ignored, and the card says so when the files change ("Installer files changed: ... not in use"). Running the installer again does not take the certificate back.

**Handing back:** choosing **Installer files** again reads the current files at once, checks them, and uses them for both surfaces. It is drawn always; it is unavailable, with the reason, when the control plane was installed without files.

Each change asks for your password and is recorded in the audit log.

A provisioner that prefers an API to files can upload instead, with a control plane access token, after the install: that certificate is an uploaded one, and the provisioner renews it by uploading again.
