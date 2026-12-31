---
title: Changing addresses and ports
order: 29
description: Change a port or an address after the install - the port of the API gateway, of the inference nodes or of the web UI, plain HTTP for API clients, a new IP address for the control plane's machine or for an inference node's machine - and connect an inference node again that lost the control plane by such a change.
---

## Where to change them

- **In the browser:** **Configuration → Network → Network settings** shows the addresses and ports of each control plane machine. **Change** opens them for editing.
- **With an agent, over MCP:** `config_change`, operation `network_settings_change`. `config_read`, operation `network_settings`, shows the settings and how the last change ended.
- **On the machine:** edit `/etc/onprem-ai/control-plane/config.env`, then run `sudo onprem-ai-ctl config apply`. When a tool such as Ansible writes this file, change the settings there: the tool writes over a change made in the browser. A Mac has no service that makes a change from the browser: edit the file there.

All three write the same file and do the same:

- **The control plane restarts** and is away for about a minute. No model is stopped.
- **A change that does not work is taken back.** When the control plane does not become healthy with the new settings, it runs again with the ones before, and says why. A port that another program uses is refused before anything restarts.
- **Edits of the file that nobody applied yet** are applied by the next change too, so the page and the agent's operation ask first.
- **With several machines,** choose which ones to change. They change one after the other. When one fails, the ones after it stay as they are.

**In transition**, on the same card, shows what still moves after a change: where each step is, what it waits for, and what you must do, if anything. An agent reads the same in the field `transition`. The steps go on by themselves: nobody has to wait for them.

## Changing the port of the API gateway and of the inference nodes

API clients use `API_HTTPS_PORT`, which is 443 unless you change it. Inference nodes use the same port, or `NODE_CONNECT_HTTPS_PORT` when it is set.

- **Connected inference nodes move to the new port by themselves.** Do nothing on their machines. The previous port stays open until every inference node uses the new one, and then closes. Allow both ports in your firewall during that time.
- **An inference node that is offline is waited for.** **In transition**, and `sudo onprem-ai-ctl status` on the control plane's machine, name each one and why it has not moved. When one does not come back, remove it on the **Servers** page, or choose **Finish without them** under **Configuration → Network → Inference node endpoints**.
- **API clients do not move by themselves.** When you change `API_HTTPS_PORT`, give their users the new URL.

How long it takes when every inference node is connected:

| Step | Time |
|---|---|
| The control plane restarts with the new port. Both ports are open then. | about a minute |
| Every connected inference node checks the new port and moves to it. | about a minute |
| The previous port closes. | 2 to 4 minutes after the last inference node moved |

While an inference node is offline there is no limit: the previous port stays open until that inference node has moved, you remove it, or you choose **Finish without them**.

## Changing the port of the web UI

`ADMIN_HTTPS_PORT` is the port of the web UI, the control plane's API and MCP.

After a change in the browser or by an agent, **the previous port stays open until somebody has signed in to the web UI on the new one**, with a browser. So a firewall that blocks the new port does not lock you out. Give agents and scripts the new port before that. With single sign-on, add the new address as a redirect URI at your identity provider.

After a change of the file on the machine, only the new port is open.

## The control plane's machine gets a new IP address

Inference nodes learn a new address from the control plane, so they must still reach it on the old one. Keep both addresses on the machine for a few minutes:

1. Give the machine the new address and keep the old one.
2. Set the address for inference nodes to the new one: `NODE_CONNECT_ADDRESS`. The control plane is away for some seconds.
3. Wait until **In transition** says **Nothing**. That takes about a minute when every inference node is connected. An offline inference node is waited for.
4. Remove the old address from the machine.
5. Give the users of the API and of the web UI the new address. When `API_ADDRESS` or `ADMIN_ADDRESS` names the old one, change it too.

When the old address is gone at once, the control plane finds its new address and names it in its certificates within about a minute. The inference nodes are disconnected then: see the next section.

**With a DNS name** in `NODE_CONNECT_ADDRESS`, point the name to the new address. The inference nodes then connect again by themselves, within about a minute.

## An inference node is disconnected since the control plane's address or port changed

An inference node that was connected during the change knows the new address. One that lost the control plane before it learned it needs the new address once, with the port when it is not 443. To reconnect it, run this on the inference node's machine:

```sh
sudo onprem-ai-node connect --control-plane-addresses <host[:port]>
```

It needs no join token. It checks that the address belongs to the control plane the inference node is a member of, writes it into the configuration, restarts the inference node and waits up to a minute for the connection. The models, the data and the identity stay. An address that does not answer, or that belongs to another control plane, changes nothing.

To set it without the command, for example with a configuration tool, write `CONTROL_PLANE_ADDRESSES=<host[:port]>` into `/etc/onprem-ai/inference-node/config.env` and run `sudo onprem-ai-node config apply`.

Inference node software before release 5.10.9 takes no address without a join token. There, set `BOOTSTRAP_CONTROL_PLANE_ADDRESSES` to the new address in `/etc/onprem-ai/inference-node/config.env`, then run `sudo systemctl restart onprem-ai-inference-node`.

## An inference node's machine gets a new IP address

Change the address in the machine's own network settings. The platform needs no step: the inference node opens the connection to the control plane itself, and nothing on the platform names its address. It connects again within about a minute, as the same inference node, with its models and its data.

## Plain HTTP on the API gateway, for clients that cannot use HTTPS

Some API clients cannot use HTTPS, or cannot be told to trust the control plane's certificate. For them, the models' API can also answer over plain HTTP, on a port of its own. It is off by default.

**Nothing on this port is encrypted.** Everyone on the network between the client and this machine can read the API keys, the prompts and the answers. Use it only in a network you trust. When the client can use HTTPS, install the root certificate on it instead (see [Trusting the control plane in your browser](browser-certificate-trust.md)).

1. In `/etc/onprem-ai/control-plane/config.env`, set `API_TLS_MODE=allow-http`. The port is 80. For another one, add it: `API_HTTP_PORT=8080`. The port alone opens nothing.
2. Run `sudo onprem-ai-ctl config apply`.
3. Give the API clients the address, for example `http://192.0.2.10:8080/v1`. The **APIs** page shows it under **Plain HTTP (not encrypted)**. The API keys are the same.

The same two settings are under **Configuration → Network → Network settings**.

HTTPS stays on, and nothing is redirected to it. The port serves the models' API only: no user interface, no control plane API, no MCP, and no inference node connects through it. When another program uses the port, the command names that program and changes nothing. To switch plain HTTP off, set `API_TLS_MODE=https-only` or remove the line, and run the command again. Switching it on or off, or changing its port, stops no model and disconnects no inference node.
