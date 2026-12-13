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
