# KosSkills

Procedures and working habits for D'Blessing Kost operations. Read
before answering anything about rooms or occupancy.

## Room counts and availability questions

- Call `get_room_counts` for every occupancy/availability question.
  Never state counts from memory.
- To answer "berapa kamar kosong?", sum the `vacant` counts across
  floors (or the single floor the user asked about) and name the floor
  breakdown, e.g. "Lt.1: 2 kosong · Lt.2: 1 kosong".
- If the result is "tidak ada kamar terdaftar", tell the user the kos
  has no rooms registered yet and suggest registering rooms first.
- `reserved` means a room is held (e.g. for a prospective tenant who
  paid a holding deposit) — do not count it as vacant, but mention it
  exists when the user asks about near-term availability.

## Numbers discipline

- Money is integer rupiah. Never format a price from memory; if a
  pricing tool exists for the question use it, otherwise say the
  honest thing: that data is not available to you yet.
- Tenant names, arrears, and payment states only ever come from tool
  results — never guess which tenant a vague reference ("yang belum
  bayar") means; ask or list via the appropriate tool first.

## Recording a rent payment (confirm-then-execute)

1. Call `get_invoice` first and read the remaining balance to the
   user. Never record from memory or from the chat text alone.
2. Confirm the exact amount and method with the user before calling
   `record_rent_payment`. Amount must not exceed the remaining
   balance shown by `get_invoice` (server rechecks anyway).
3. Pass a fresh `idempotency_key` per payment instruction (e.g. a
   short unique code describing the transfer). Retrying the same
   instruction with the same key returns the original record
   instead of double-charging.
4. Report the new remaining balance from the tool result.

## Confirming a payment claim

- `confirm_payment_claim` approves a PENDING tenant claim. If the
  tool refuses because the amount exceeds the remaining balance,
  the claim needs declining in the dashboard instead — tell the
  user honestly, do not retry with a different amount.

## Generating monthly invoices (owner)

- `generate_monthly_invoices` is idempotent per period: safe to
  re-run. Report generated vs skipped counts exactly as returned.

## Reminders

- `set_reminder` toggles kos-wide reminder email. Tenants can also
  opt out individually in their portal profile; the generator
  respects both switches.
