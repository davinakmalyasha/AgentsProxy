// NOT DEPLOYED — historical design only.
//
// This function was designed as the serverless drain for
// notify_jobs (Database Webhook on INSERT + pg_cron backstop, see
// ops/schedule-delivery.sql), but it was never deployed:
// ops/RUNBOOK-delivery.md is explicit that on Vercel there is no
// notify sender and pending notify_jobs accumulate. Do not rely on
// this file for delivery. Deploying it (and replacing sendOne()'s
// wa.me-only sender with a real provider) is the way to wire a
// serverless sender; until then the Go ticker (BACKGROUND_TICKERS)
// is the only drain. Claim plumbing (visibility timeout, archive
// after maxAttempts) is unchanged from that design.
//
// DONE: Vercel/Supabase split / STANDARDS A, E
import "jsr:@supabase/functions-js/edge-runtime.d.ts";
import postgres from "npm:postgres@3.4.7";

/** Mirrors notify.maxAttempts (internal/notify/queue.go). */
const MAX_ATTEMPTS = 3;
/** Mirrors notify.vtInterval. */
const VT_SECONDS = 60;
const BATCH = 20;
const SEND_TIMEOUT_MS = 10_000;

/**
 * Shared-secret gate. The Database Webhook and pg_cron caller already
 * send `Authorization: Bearer <delivery_auth_token>`; the function used
 * to ignore it, so the endpoint was open to anyone who knew the URL.
 */
async function authorized(req: Request): Promise<boolean> {
  const want = Deno.env.get("DELIVERY_AUTH_TOKEN") ?? "";
  if (want.length < 32) return false;
  const header = req.headers.get("Authorization") ?? "";
  if (!header.startsWith("Bearer ")) return false;
  const enc = new TextEncoder();
  const [got, expected] = await Promise.all([
    crypto.subtle.digest("SHA-256", enc.encode(header.slice("Bearer ".length))),
    crypto.subtle.digest("SHA-256", enc.encode(want)),
  ]);
  const a = new Uint8Array(got);
  const b = new Uint8Array(expected);
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a[i] ^ b[i];
  return diff === 0;
}

interface ClaimedJob {
  id: string;
  to: string;
  text: string;
  read_ct: number;
}

/**
 * Zero-credential default, identical to notify.WaMeSender: WhatsApp
 * Business messaging needs a provider (Meta Cloud API / Twilio) plus
 * business verification, so until then we emit a wa.me deep link.
 * Replace this one function to go live.
 */
async function sendOne(to: string, text: string): Promise<void> {
  const link = `https://wa.me/${encodeURIComponent(to)}?text=${encodeURIComponent(text)}`;
  // Do not log the destination or the body: a phone number is PII and
  // the message text can contain a customer name or booking detail.
  const masked = to.length > 4 ? `***${to.slice(-4)}` : "***";
  console.log(JSON.stringify({ event: "notify_wa_me", to: masked, text_len: text.length }));
  await Promise.resolve();
}

Deno.serve(async (req) => {
  if (!(await authorized(req))) {
    return new Response("Unauthorized", { status: 401 });
  }
  const dsn = Deno.env.get("DELIVERY_DATABASE_URL");
  if (!dsn) {
    return new Response("DELIVERY_DATABASE_URL not set", { status: 500 });
  }
  const sql = postgres(dsn, { max: 1, prepare: false });

  const report = { claimed: 0, sent: 0, archived: 0, failed: 0 };

  try {
    // The claim functions RETURNS SETOF jsonb, so each row is a single
    // column `j` holding the payload.
    const rows = await sql<{ j: ClaimedJob }[]>`
      select j from private.claim_notifications(${BATCH}, ${VT_SECONDS}::int) as j
    `;
    const batch = rows.map((r) =>
      (typeof r.j === "string" ? JSON.parse(r.j) : r.j) as ClaimedJob
    );
    report.claimed = batch.length;

    for (const job of batch) {
      try {
        await sendOne(job.to, job.text);
        await sql`select private.delete_notification(${job.id}::bigint)`;
        report.sent++;
      } catch (err) {
        console.error(JSON.stringify({
          event: "notify_send_failed",
          id: job.id,
          // Never log the raw recipient; keep the last four digits only.
          to: job.to.length > 4 ? `***${job.to.slice(-4)}` : "***",
          // read_ct was incremented by the claim, so it IS the attempt.
          attempt: job.read_ct,
          err: err instanceof Error ? err.message : String(err),
        }));
        if (job.read_ct >= MAX_ATTEMPTS) {
          // Archived, not dropped: the Go driver does the same so a
          // failed notification stays inspectable.
          await sql`select private.archive_notification(${job.id}::bigint)`;
          report.archived++;
        }
        report.failed++;
      }
    }
  } catch (err) {
    console.error(JSON.stringify({
      event: "notify_driver_error",
      err: err instanceof Error ? err.message : String(err),
    }));
    await sql.end({ timeout: 1 });
    return new Response(JSON.stringify({ ...report, driver_error: true }), {
      status: 500,
      headers: { "Content-Type": "application/json" },
    });
  }

  await sql.end({ timeout: 5 });
  return new Response(JSON.stringify(report), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
});
