# Locks and immutable tags

Like ACR's `write-enabled=false`, a lock protects content from being changed
or deleted, by people and by the prune.

| Lock | Effect |
| --- | --- |
| Tag (`acme/api:prod`) | the tag cannot be moved to another image or deleted; pushing the same image again is allowed |
| Manifest (`acme/api@sha256:…`) | the image cannot be deleted (its tags can still be removed) |
| Repository (`acme/api`) | no pushes and no deletes in the repository at all |

```bash
ociless lock   -registry https://<host> -token $PUSH_TOKEN -reason "release 1.4" acme/api:prod
ociless lock   -registry https://<host> acme/api@sha256:…            # Entra sign-in
ociless lock   -registry https://<host> acme/api                      # the whole repository
ociless unlock -registry https://<host> acme/api:prod
```

or from the web UI, or the API: `PUT` / `DELETE
/ociless/api/repositories/<name>/locks/tags/<tag>` (`/locks/manifests/<digest>`,
`/locks/repository`), with `{"reason": "..."}`. Locking and unlocking needs
delete access (`Registry.Delete`). Locks record who set them and when, and
send `lock` / `unlock` webhook events.

A refused push or delete gets `403 DENIED` with the reason, for example
`tag prod is locked: it already points to sha256:…`.

## Immutable tags

`OCILESS_IMMUTABLE_TAGS` (Bicep `immutableTags`, deploy.sh `IMMUTABLE_TAGS`)
lists tag patterns that behave as locked once they exist:

```bash
OCILESS_IMMUTABLE_TAGS="v*,release-*"
```

`v1.2.3` can be pushed once; re-pushing the same image is fine, pushing a
different one under the same tag is refused, and nobody can delete it. `latest`
and branch tags stay movable. Patterns use `path.Match` syntax (`*`, `?`,
`[a-z]`).

## And the prune

The prune keeps every locked tag, every locked manifest and everything in a
locked repository, as if pinned, and so is everything they reference. Pass
the immutable patterns to the prune too (`OCILESS_IMMUTABLE_TAGS` is read by
`ociless prune` and the Bicep job), otherwise an immutable tag that falls out
of `KEEP_TAGS` would be deleted and could then be pushed again with other
content.

Locks are small objects under `repositories/<name>/_locks/`; anyone with
write access to the storage account can still remove them, as with any
registry data.
