# Control-plane mode: which auth paths stay on Dispatch

In control-plane mode (`VBCDX_LINK_ADDR` set) the control plane is the one
identity provider for people and agents. Dispatch stops being a second front
door. This note records the decisions for the surfaces that are not the link
itself.

## Off: Dispatch's own agent surface

- `/agent/v1/ws`, `/agent/v1/me`, `/agent/v1/messages` are not registered;
  they answer 404.
- The console's agent enrol, workspace-token rotate/revoke and agent-token
  rotate/revoke routes are not registered either; they answer 404. They
  would mint `dsp_agent_…` credentials, which open nothing in control-plane
  mode. The 404 is the same one an unknown path gets: it names no mode.
- The read-only agent lists (`GET …/agents`, agent detail) stay: they show
  what the control plane's agents did, and issue no credentials.

## Deferred: console sign-in

The console still signs people in with Dispatch's local accounts or OIDC.
Moving that to control-plane auth is rule 2's remaining work and is a
separate card. Until it lands, a control-plane-mode deployment must keep its
console sign-in configured (and reachable only from wherever the operator
puts it); it is not an agent path, so it does not reopen the agent surface.

## Removed signing keys

Dispatch fetches the control plane's key set at start-up, and after that
only when an assertion arrives and the set is older than five minutes, or
when an assertion names a kid it doesn't know. There is no background fetch.

So a signing key the control plane removes is refused from the first
successful refresh after the removal, not from the removal itself:

- with steady traffic, at most five minutes after the last fetch before the
  removal, plus the 70 s an assertion it signed while the key was current
  stays valid;
- on a service that receives no traffic, not until the first request that
  follows, however late, and that request can itself be signed by the
  removed key.

To revoke a key at once, restart the service: the start-up fetch drops it.
The age is a build-time constant, not a setting.
