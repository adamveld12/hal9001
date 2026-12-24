# hal in Tern

A [Tern](https://stencil.so/tern) plugin with one block, `hal`: pending approvals and inbox notes in one list, with the
detail beside it (or in its place in a narrow pane), and a separate list of sensors. It is a client of hal's REST API and
keeps no data of its own.

## Install

```sh
tern plugin link /path/to/hal9001/integrations/tern
```

Then open "New hal block" from the palette. The optional **hal inbox** widget (palette › Edit widgets…) shows the
pending and unread counts, also while no block is open.

## URL

The block talks to `http://localhost:9001`. Click the address at the top right to change it. `https` works with any
host; `http` only with `localhost`, `127.0.0.1` and `[::1]`. The plugin stores and sends no credentials: hal has to
trust the connection, as localhost or by your Tailscale identity.

## Pause and activity

The top bar shows how many flow and agent runs are running and queued. **Pause** stops sensors and new nodes for all of
hal and lets running work finish; **Resume** starts them again. Killing running work is only in the web UI.

## Sensors

The **Sensors** filter lists every sensor with its state, last run and next poll; they are not part of **All**. A sensor's
detail shows its recent runs and offers:

- **Run now**: polls once and shows the outcome when the poll ends.
- **Run now + replay seen items**: also sends already-seen items to the sensor's flows again, which starts live flow
  runs. It asks for a second click.
- **Pause** / **Resume**: that sensor's scheduled polls only. Run now still works on a paused sensor.

While all of hal is paused, the run buttons are disabled. No key runs, pauses or resumes a sensor, and `a` `d` `c` `e`
`s` `u` `x` do nothing here. Resetting, editing, injecting events and env values are only in the web UI.

## Keys

| Key | Does |
| --- | --- |
| `j` `k`, arrows | Move in the list |
| `Enter` | Open the selected item |
| `Esc` | Leave a text field, else close the detail |
| `e` `s` `u` | Archive, star, mark read or unread (notes) |
| `x` | Select the note for bulk archive or mark read |
| `a` `d` `c` | Approve, deny, deny and stop, only with that approval's detail open and no field focused |
| `r` | Reload and reconnect |
| `o` | Open in hal's web UI |
| `⌘⏎` / `Ctrl+Enter` | Send the reply |

Decisions are not confirmed first. So that a held key decides only one approval, `a`, `d` and `c` wait for a second
without them, and for a second on an approval reached by auto-advance.

## Limits

- At most 1000 pending approvals and 1000 unarchived notes are loaded, and a sensor shows its 10 latest runs. There are
  no filters beyond All, Approvals, Notes and Sensors, no search, no history of decided approvals and no permanent
  delete.
- Traces, runs, conversations and agent chats open in the web UI only.
- Images in Markdown become links and raw HTML is shown as text.
