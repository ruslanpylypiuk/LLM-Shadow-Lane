# Database roles

The proxy sits in front of production traffic and the worker calls models it does not control. Neither needs the rights of the user that owns the schema, so `shadowlane migrate` keeps three narrower roles.

## The roles

| Role | For | May | May not |
|---|---|---|---|
| `shadowlane_capture` | the proxy | call `shadowlane_capture` and `shadowlane_snapshot`, the two functions that write a capture and a counter snapshot | read or write any table, including the captures it just wrote |
| `shadowlane_worker` | the worker | read captures and runs; lease, finish and delete work; write attempts and answers; move a run's status and its reserved and spent amounts; set a member's outcome | create a run, raise a run's budget or member limit, change a run's spec, change or delete a capture, delete attempts or answers |
| `shadowlane_report` | `shadowlane report` and anything that only reads | read every table | write anything |

The user that owns the schema does the rest: migrations, `open`, `close`, `cancel`, `replay`, `import`, `rescore`, `calibrate` and `purge`.

The roles cannot log in. A login user gets a role's rights by membership, so passwords are managed apart from privileges:

```sql
CREATE ROLE shadowlane_proxy_login  LOGIN PASSWORD '...' IN ROLE shadowlane_capture;
CREATE ROLE shadowlane_worker_login LOGIN PASSWORD '...' IN ROLE shadowlane_worker;
CREATE ROLE shadowlane_reader       LOGIN PASSWORD '...' IN ROLE shadowlane_report;
```

Nothing in this repository creates those login users or stores their passwords. Create them with whatever manages your other database users, and keep the passwords in a secret manager.

## How the rights are kept

`migrate` creates the three roles if they are missing and then calls `shadowlane_grant_roles()`. The function revokes everything each role holds on the schema's tables and functions and grants the set above again. It runs on every `migrate`, not only when a migration is applied, so:

- a right granted by hand does not survive the next deploy;
- a table added by a later migration is covered;
- a role that was missing at the first migration is picked up at the next one.

Where the migrating user may not create roles, the missing roles are skipped and `migrate` says so. Have an administrator create them (`CREATE ROLE shadowlane_capture NOLOGIN`, and so on) and run `migrate` again.

Roles belong to the PostgreSQL server, not to one database. Two shadowlane databases on one server share the three role names, and a login user that is a member has the role's rights in both. Use separate servers, or revoke `CONNECT` on the database a user should not reach.

## In the chart

```yaml
database:
  existingSecret: shadowlane-db-owner          # migration and cleanup jobs
  proxyExistingSecret: shadowlane-db-proxy     # a member of shadowlane_capture
  workerExistingSecret: shadowlane-db-worker   # a member of shadowlane_worker
```

Each Secret has one key, `url`. With all three set, no long-running pod holds the owner's credentials. With only `existingSecret` set, everything connects as the owner, as before.

The CLI verbs that change runs need the owner's URL. Run them from a machine or a Job that has it, not from the worker pod. The kind demo passes the owner's URL to the CLI as a flag for that reason, which is acceptable only for a throwaway password.

## What was checked

- Every end-to-end test runs with the proxy connected as a member of `shadowlane_capture`, the worker as a member of `shadowlane_worker` and the reports as a member of `shadowlane_report`. The scenario covers shadow runs, replay, sweeping, budgets and reports with payloads.
- [`roles_test.go`](../internal/e2e/roles_test.go) checks what each role is refused: 6 statements for capture, 12 for the worker and 5 for the reader, each of which must fail with PostgreSQL's permission error, plus DDL. It also checks that a second `migrate` removes a right granted by hand and restores one that was revoked.
- `make demo` runs the proxy and the worker in kind as scoped users.

- By hand, on a throwaway PostgreSQL 17: `migrate` as an owner without `CREATEROLE` succeeds and reports that none of the roles exist, as an owner with `CREATEROLE` and no superuser rights it creates them, and after that the first owner's `migrate` grants them their rights.

Not checked: Amazon RDS, and any PostgreSQL older than 17.
