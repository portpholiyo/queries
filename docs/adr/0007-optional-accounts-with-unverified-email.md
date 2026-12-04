# 0007. Optional accounts with unverified email addresses

- Status: Accepted
- Date: 2026-12-05

## Context
Visitors with several queries had to keep every query ID. They should be able to see their queries in one place, without the service sending email or depending on another provider.

## Options considered
1. One-time codes by email: proves ownership, but needs a sending provider.
2. List queries for whoever types an email address: anyone who knows the address could read them.
3. Email and password accounts, with the address checked for syntax only.

## Decision
Option 3, optional. Because the address is unverified it grants nothing by itself: a query belongs to an account only if it was sent while signed in, or added by its query ID. Asking without an account and reading by ID ([ADR-0001](0001-query-id-as-bearer-capability.md)) are unchanged.

## Consequences
- No third party is involved.
- There is no password reset; query IDs still work.
- Someone can register another person's address and block its use, and sign-up reveals that an address is taken.
- The service now holds personal data: addresses are encrypted at rest, accounts can be deleted by their owner, and unused ones are removed after 12 months.
- Losing the encryption keys makes existing accounts unusable.
