# Offsite backup runbook

The `backup` workflow produces a portable `pg_dump` of `public`, `private`,
and every `project_*` schema, encrypts it with [age](https://github.com/FiloSottile/age),
uploads it to an S3-compatible bucket, verifies the remote size and checksum,
and restores it into a scratch PostgreSQL 17 cluster before the run is
considered successful.

No plaintext dump is uploaded as an artifact. The runner deletes the gzip
file after encryption. The encrypted GitHub artifact is a seven-day
convenience copy; the S3 object is the offsite recovery point.

## 1. Create the age identity offline

On an offline administrator machine:

```sh
age-keygen -o agents-proxy-backup-key.txt
# Keep agents-proxy-backup-key.txt in an offline password manager.
# Copy the public recipient line (age1...) into BACKUP_AGE_RECIPIENT.
```

Never commit the private identity. `BACKUP_AGE_IDENTITY` is a **production
environment secret** used only by the restore-smoke job. `BACKUP_AGE_RECIPIENT`
is the inline `age1...` public recipient (not a recipients-file path) and can
be an environment variable. The workflow passes it with `age -r`; `-R` is for
recipient files and would make encryption fail.

## 2. Create the bucket

Use a dedicated account/bucket with:

- versioning enabled;
- Object Lock enabled (compliance or governance mode with a retention period
  at least as long as the backup lifecycle);
- Block Public Access enabled;
- TLS-only bucket policy;
- server-side encryption with a customer-managed KMS key where available;
- lifecycle expiration at 90 days (or your chosen retention window);
- cross-region replication if the production database is single-region.

The workflow never makes an object public. The OIDC role needs only:

- `s3:PutObject` and `s3:GetObject` for `arn:aws:s3:::<bucket>/<prefix>/*`;
- `s3:ListBucket` and `s3:HeadObject` for the bucket;
- `kms:Encrypt`, `kms:Decrypt`, and `kms:GenerateDataKey` for the KMS key.

## 3. Configure GitHub OIDC

Create an IAM role with a trust policy restricted to this repository and the
`production` environment:

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": { "Federated": "arn:aws:iam::<account>:oidc-provider/token.actions.githubusercontent.com" },
    "Action": "sts:AssumeRoleWithWebIdentity",
    "Condition": {
      "StringEquals": {
        "token.actions.githubusercontent.com:aud": "sts.amazonaws.com",
        "token.actions.githubusercontent.com:sub": "repo:<owner>/<repo>:environment:production"
      }
    }
  }]
}
```

Set these **production environment variables**:

```text
BACKUP_AGE_RECIPIENT=age1...
BACKUP_AWS_ROLE_ARN=arn:aws:iam::<account>:role/agents-proxy-backup
BACKUP_S3_BUCKET=<bucket>
BACKUP_S3_PREFIX=agents-proxy/production
BACKUP_AWS_REGION=ap-southeast-1
BACKUP_KMS_KEY_ARN=arn:aws:kms:ap-southeast-1:<account>:key/<key-id>
```

Set these **production environment secrets**:

```text
BACKUP_DATABASE_URL=<backup_reader DSN, BYPASSRLS, sslmode=require>
BACKUP_AGE_IDENTITY=<private age identity>
```

`BACKUP_DATABASE_URL` must use the `backup_reader` role created by migration
062. Do not reuse the migration/admin credential.

### Interim mode: no S3 bucket yet

If `BACKUP_S3_BUCKET` is unset, the workflow still encrypts the dump with the
age recipient and keeps it as a **90-day encrypted GitHub artifact**, and the
restore smoke downloads that artifact instead of S3. This is an intentional
degraded mode: it keeps encrypted, restorable backups running while the bucket
and OIDC role are being provisioned. The job emits a warning annotation. Set
`BACKUP_S3_BUCKET` and `BACKUP_AWS_ROLE_ARN` to switch to the offsite copy
without any code change.

### Restore sequence

Restoring a dump is three commands, in this order:

```sh
psql "$TARGET" -f scripts/restore-roles.sql
gunzip -c backup.sql.gz | psql "$TARGET" -v ON_ERROR_STOP=1
psql "$TARGET" -f scripts/restore-grants.sql
```

`restore-grants.sql` re-applies schema USAGE for the definer roles. Without it,
a `pg_dump` schema-ACL reset can leave `registry_reader` unable to read
`public.clients` from `private.tenant_lookup`.

## 4. Test

Run `.github/workflows/backup.yml` with **Run workflow** on `main`. The run is
accepted only when:

1. `pg_dump` completes and the role check proves BYPASSRLS is active;
2. age encryption succeeds;
3. the S3 object size matches the local encrypted file;
4. the checksum verifies after download;
5. the scratch PostgreSQL restore succeeds;
6. the runtime role can resolve a tenant through `private.tenant_lookup` and
   read a project table through the tenant GUC.

Record the run URL, object key, checksum, and restore result in the operations
log. Run a manual restore drill at least quarterly.

## 5. Scope limits

`ops/backup.sh` deliberately dumps only application schemas. It does **not**
back up Supabase-managed auth, storage objects, Vault secrets, `pg_cron`/`pg_net`
configuration, database extensions, or Edge Function source. Those require
separate exports from their owning platforms:

- Storage objects: export the `REPORT_BUCKET` and `MEDIA_BUCKET` contents plus
  bucket policies.
- Vault secrets: export through the Supabase dashboard/API with a separate
  encrypted secret bundle.
- `pg_cron`/`pg_net`: export the `cron` job definitions and vault secret
  references.
- Edge functions: export source plus configuration and deploy with the same
  pinned versions.
- Auth configuration: export provider settings, email templates, and redirect
  URLs.

A database restore is not a complete service restore until those artifacts
have also been recovered.
