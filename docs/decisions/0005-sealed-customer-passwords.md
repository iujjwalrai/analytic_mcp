# 0005. Versioned AES-256-GCM sealing with the connection id as AAD

Status: accepted

## Context

Customer database passwords must be stored so that a copy of the platform database alone does not reveal them.

## Decision

Seal each password with AES-256-GCM using `AMCP_ENCRYPTION_KEY`, in the format `version | key id | nonce | ciphertext`, with the connection's id as additional authenticated data.

## Consequences

A ciphertext moved to another row fails to decrypt. The version and key id leave room for key rotation and a later KMS envelope scheme without a data migration.
