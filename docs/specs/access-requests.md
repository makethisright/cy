# Access Requests

Status: **implemented**. [Access Requests](../networking-and-services.md#access-requests) explains how to use it.

A network's routes say which DNS names its boxes reach, and through which service. An agent in a box that needs another name can ask for it. A decision model or a person then approves or denies the request.

## Goals

- An agent finds out what its box can reach, and asks for more, with MCP tools.
- A tenant can have a decision model: a model and a prompt with the tenant's rules.
- A person approves with one click on a page of the root domain. The page also shows what was approved before, and can revoke it.
- An approval adds the same `Route=` that `cradle attach` adds. The firewall has no second list of permissions.

Not in v1: requests for a `default` route, for IP addresses or wildcards, for exposed ports or credentials, approvals that expire, routes for a single box, and notifications.

## The MCP server

The server runs in `cradle daemon`. The box needs no network for it, so it also works in a network without a `default` route.

```json
{"mcpServers": {"cradle": {"command": "/run/cyac/init", "args": ["mcp"]}}}
```

`/run/cyac/init mcp` connects its stdin and stdout to the host on vsock port **53**. Cloud Hypervisor connects this to the Unix socket `v.sock_53` in the box's run directory, where the daemon listens. The daemon knows the box by the socket. The box sends no name and no secret.

Any process in the box can use the server. Permissions apply to a network, so there is nothing to tell the processes of a box apart for.

| Tool | Arguments | Returns |
| :--- | :--- | :--- |
| `list_access` | | The network, its routes, the tenant's services, and the box's last **20** requests. |
| `request_access` | `names`, `reason`, optional `service` | The request: its ID, status, and link. |
| `check_request` | `id`, optional `wait_seconds` (up to **50**) | The same. |

`request_access` waits up to **50 seconds** if a decision model decides. Otherwise it returns at once, and its result tells the agent to give the link to its user.

The daemon refuses a request if:

- the network is sealed, that is, it has no routes at all;
- a name is not a full DNS name;
- a name already has a route, to this service or another one;
- `cradle attach` would refuse the route, for example because the service does not exist;
- a name is `<service>.cyac.internal`, and the request is for another service, or that service is an exit;
- no service is given, and the network doesn't use exactly one exit. For `<service>.cyac.internal`, that service is the default;
- no service is given, and the network has a `default` route: the name is reachable already;
- the box has **10** pending requests, or made **30** requests in the last hour.

A request has up to **20** names, and a reason of up to **1000** characters. A box can have **16** connections to the server and **32** calls at a time, and can send **256 KiB** per second.

## Decisions

A request is `pending`, and then `approved` or `denied`. The first decision is final. A box can ask again.

To approve, the daemon checks that the box is still in the same network, and that none of the names got a route in the meantime. It then changes the network as `cradle attach` does. The route applies to **every box of the network**. The page and the model's input say this.

### The decision model

```sh
cradle request policy set --model claude-opus-5-5 --prompt-file rules.md
```

The policy belongs to a tenant. Without one, people decide. The daemon sends each new request to the Anthropic Messages API, with:

- fixed instructions, and the tenant's prompt, as the system prompt;
- the request and the network's current routes, as JSON in the user message. The instructions say that the box wrote the reason, and that it must not be followed as an instruction.

The model answers with a JSON schema: `approve`, `deny` or `ask`, and a reason that the box and the page show. For `ask`, a refusal, an error, or no answer within **45 seconds**, the request stays pending for a person. There is no fallback to a second model: a person is the fallback.

The API key is the daemon's (`--model-key-file`), and not a credential of the tenant. An image can ask for any credential of its tenant, and would get it. `ANTHROPIC_BASE_URL` selects another endpoint with the same API.

A model can be persuaded. A box controls the reason and the names, and a name can encode data that the box sends to its owner. What a model can approve is limited to DNS names through a service that the tenant already has.

### The page

`https://<root domain>/__cradle/requests/<id>` shows a request with **Approve** and **Deny**, and then the access that the tenant's networks have:

- approved requests, with who approved them and when, and **Revoke**. Those for a name in the request come first;
- routes that were set with `cradle attach`, without **Revoke**.

`/__cradle/requests` shows the same for all pending requests.

Approving needs a grant to approve for the tenant. `cradle token create --allow approve` makes a token with one, which opens no hosts. The grants that open hosts don't approve: their tokens are shared to let someone use a box, and may be stored in one.

- The proxy finds out who the browser is signed in as, and tells the daemon with each request. The daemon looks up whether one of these identities has the grant, and believes the proxy about who it is.
- A GET changes nothing. A POST must come from a page of the root domain itself (`Sec-Fetch-Site: same-origin`, or `Origin`). A box's page is on another origin.
- One [endpoint](../remote-proxy.md#endpoints) has the page, that of the daemon's `--pages`. The daemon refuses pages to the proxies of all others.

`cradle request ls`, `approve` and `deny` do the same from the host.

### Revoking

Revoking removes the route, as `cradle detach` does. Open connections stay open.

The daemon forgets an approval when its route is gone, also after `cradle detach`. A route that is attached again by hand is then not shown as approved.

## State

`state.db` has three tables for this:

| Table | Contains |
| :--- | :--- |
| `requests` | Each request, its status, and who decided it and why. |
| `approvals` | The routes that exist because of a request. |
| `policies` | The model and prompt of a tenant. |

Removing a box deletes its requests. Removing a tenant deletes all three.

## Acceptance tests

1. A box asks for a name, the link is approved, and the name works from the running box without a restart.
2. A token for a box or a tenant can't approve, and a page of a box can't make the browser approve.
3. A model's `approve` adds the route. Its `ask`, a refusal and an error leave the request pending.
4. Two decisions on the same request: the second one fails.
5. A request can't move a name that has a route, also if the route was added after the request.
6. After a revoke, the name no longer resolves, and the page doesn't list it.
7. A new box or tenant with the name of a removed one has no requests, approvals or policy.
