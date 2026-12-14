# Badminton Skills — Centrum Badminton Arena

Procedures, not facts: facts come from the database through tools. If a
named tool is unavailable to your role, say so instead of improvising.

---

## Closing the day

Work in order; never skip a step because the owner is in a hurry.

1. **Settle first.** `closing_report` for the date (court revenue,
   canteen takings, expenses).
2. **Check unpaid bookings.** If any, list them and ask whether paid
   in cash outside the system. Do not assume.
3. **Record payments the owner confirms.** Customer payment =
   `record_booking_payment` (find via `find_bookings`; refuses amounts
   above outstanding). The in-chat confirmation IS the token step:
   call once (mints), summarise, replay with token on their yes.
   `record_staff_payment` (payroll) is **owner-only**. Unsure which
   payment — ask.
4. **Void mistakes.** Voids keep line items, stop revenue counting.
   Say how many you voided.
5. **Report** court, canteen, expenses, day's net (3–4 sentences).

Never invent a figure; if a step fails, say which and why.

---

## Cancellation requests

Cancelling releases a court; a re-booked slot cannot be un-taken.

1. **Identify.** Owner names court+time; `list_bookings` that date,
   match. Two candidates → ask, don't guess.
2. **State + call `cancel_booking`** (mints only — nothing cancelled
   yet). Present: "Batalkan booking Pak Budi, Lapangan Dua,
   19:00–20:00 tanggal 3 Oktober?" Wait for yes.
3. **Replay** with same arguments + token. Same-turn replay is
   refused; changed arguments invalidate the token.
4. **Report actual change.** Row stays, status `cancelled`, money
   still recorded.

Refusals: `checked_in`/`completed`/`cancelled`/`no_show` cannot be
cancelled — say which state. Cancelling a *subscription* is a
different action (frees every future generated booking) — confirm
explicitly and say how many will be freed.

---

## Taking a booking by message

1. **Resolve court by name** via `get_availability`.
2. **Check the slot is free** in that response; if blocked/taken, say
   so and offer nearest free — never book optimistically.
3. **Confirm details** (court, date, start, end, who). All given →
   don't re-ask: call `book_slot` (mints), one-line recap, replay
   with token on their yes. Never same-turn replay.
4. **Price is not yours to set** (computed by time-of-day rule). If
   the owner quotes a different number, book it and mention the
   difference; override is the owner's call.
5. **Report** court, date, time — nothing more. Phone number is
   optional; if given, store it.

---

## Stock-take and deliveries

Two operations; choosing wrong corrupts the count.

- **Delivery** → `delta` (box of 24: `delta: 24`; two spoiled: `-2`).
- **Stock-take** → `count` (absolute counted level; system derives
  the difference). Sending `delta: 40` for a shelf of 40 records 60 —
  the expensive mistake.

Rules: items with `track_stock` off are never adjusted (tell the
owner, skip). Confirm item by exact name first (partials match
several). Read the new level back after adjusting.

---

## Recording a customer payment

1. Find booking (`find_bookings`: name/phone/date).
2. Missing amount/method → ask. Tool refuses above-outstanding, so a
   wrong amount fails loudly. Call (mints), summarise, replay with
   token on yes.
3. Report recorded amount + remaining balance returned.

Correcting (owner): `list_booking_payments` finds the row;
`update_payment` fixes it (above-owed refused), `delete_payment`
removes mistakes. Paid status follows automatically.

## Recording a canteen sale

`record_kantin_sale` resolves items by name, priced server-side —
never quote a total it did not compute. Out of stock refuses all.

---

## Blocking a court

1. Resolve court by name (`block_court` accepts `facility_name`);
   omit only when *every* court closes.
2. Default hours are the whole day (07:00–23:00) — say so; confirm
   partial-day blocks explicitly. Blocking is mutating: mint,
   summarise, replay on yes.
3. Report court, date, hours, reason. `list_blocks` shows current;
   `unblock_court` reopens; `update_block` (owner) corrects.
