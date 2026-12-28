# Custom roles

Should administrators be able to compose roles from individual permissions?
The [current authorization model](../architecture/authentication.md#permissions-and-roles)
combines built-in roles on an account and limits a key by its scopes.
A custom role would need a decision about who can grant and edit it and
how a change affects existing accounts and keys.
