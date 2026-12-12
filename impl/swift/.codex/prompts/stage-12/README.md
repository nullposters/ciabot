# Stage 12 — Video uploads and tracking stickers

Use the [extension plan](../../implementation-plan-extensions.md#12-video-uploads-and-tracking-stickers) and [dispatch instructions](../README.md). These prompts were drafted from `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0`. Record the exact revision containing the applicable prerequisites before dispatch.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [12.1 Preserve fetch URLs and rule defaults](12.1.md) | 12a | Stage entry for link planning. Use 9a's command routes for final wiring. |
| [12.2 Fetch one playable video locally](12.2.md) | 12b | 12a's link contract. Can start before 12a lands. |
| [12.3 Deliver uploads and residual links](12.3.md) | 12c | Integrated 10c, 12a, 12b |
| [12.4 Make sticker delivery conditional](12.4.md) | 12d | 9a and 10c. Final delivery wiring uses 12c's result. |

12a hands off ordered reply candidates that pair each fixed fallback link with its optional original-site fetch URL, and the existing preview coverage information. 12b owns the fetch boundary and returns one playable attachment within the caller's byte budget or a failure for link fallback. 12c owns delivery and hands 12d the confirmed target, whether any fix went out, and the separate preview coverage result. Preserve the original guild, author and message timestamp through that handoff.

Keep one writer on settings, commands and their shared tests at a time. Hand them from 12a to 12d after the rule changes land. 12d can start isolated policy work while 12c owns the pipeline and adapter. Hand off the shared delivery files after 12c lands. Coordinate with 11c if it is still editing the pipeline and preserve its redaction and draw ordering. Use 7d's recording Discord client for adapter checks.

Owner review remains open for provisioning a local `yt-dlp` and temporary storage, and for the proposed normal boost-tier limits and link fallback on fetch failure. Proceed with offline checks. Confirm deployment prerequisites before claiming live upload support.

Run `swift test --force-resolved-versions` from `impl/swift/` on the integrated revision. Report named cases, outcomes and any remaining spec, fixture or deployment gaps. Leave the work local.
