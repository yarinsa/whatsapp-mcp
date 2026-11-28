# WhatsApp MCP connector: open issues (28 Nov 2026)

## Bugs

1. **Fixed (28 Nov):** `_same_name` now normalizes both names in the chat, channel and list checks. **Name match fails for chat names with trailing whitespace.**
   Repro: group "The Minsky's " (`972549174052-1466870003@g.us`). Each of these is refused:
   "The Minsky's (jid)", "The Minsky's  (jid)" (with the space), and the bare JID (fails the format check).
   Root cause: `_CHAT_ENTRY` in `whatsapp-mcp-server/main.py` strips whitespace around the entry's
   name, but `_resolve_chat` compares it to the stored name untrimmed (`name.casefold() != actual.casefold()`),
   so a stored name with a trailing space can never match.
   Fix: normalize both sides before comparing (strip, collapse inner whitespace, unify ' and ’ apostrophes,
   Unicode NFC). Consider also accepting a JID-only recipient.
   Every tool that goes through `_resolve_chat` has this bug: send_message, mark_*_read, leave_groups,
   set_chats_in_list. The list-name check (~line 739) and the channel check (~line 639) do their own comparisons, so check those too.

2. **Mark read fails with 409 / LTHash mismatch** (app state `regular_low`, patch v307, snapshot v427).
   - Persisted on the build started 2026-11-22 17:18 UTC.
   - **Not fixed yet.** On the build deployed 2026-11-28 00:26 UTC (`d56a797`), it still failed for Moshe:
     read receipts went out, but the badge didn't clear. The full snapshot resync also failed at v427, and the
     new phone-recovery request timed out after 20s, probably because WhatsApp wasn't open on the phone.
   - Next: retry with WhatsApp open on the phone. If recovery still doesn't arrive, re-link the device.
     Consider a longer timeout, or an async recovery that applies whenever the phone replies.

## Sync load (done 28 Nov)

- `sync_unread` used to download `regular_low` and `regular_high` in full on every run (and after every
  reconnect). Now it does one full snapshot per collection per process start (failed ones retried every 6h)
  and incremental fetches after that; phone markers are kept current from live app-state events.
- The history backfill stops after 2 unanswered requests in a row (phone offline) instead of waiting through
  up to 40 timeouts, and reports `phone_offline` and `chats_skipped`.
- A 409 conflict resyncs incrementally instead of deleting and re-downloading the collection.

## Missing features

3. **Partly done (28 Nov):** `download_media` returns images, video frames and voice notes inline (downloads deleted after a day unused; the 403 on every download is fixed). Still open: transcribing voice notes, returning document contents.
4. **Done (28 Nov):** `mute_chats` (8h / 1w / always / off), `archive_chats`, `pin_chats`. Pin and archive use `regular_low`, so they queue while bug 2 lasts.
5. Labels, flags, and marking chats red.
6. Chat lists: reorder them and hide the built-in ones.
7. Not available in Claude voice calls.

## Misc

8. GitHub Issues are disabled on `yarinsa/whatsapp-mcp` (the fork). Enable them, or file upstream.
9. Use Haiku for the scan/triage pass to save tokens.
