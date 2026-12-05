# templ Storybook integration

`package storybook` serves templ components through a Storybook server and a
small Go preview endpoint:

- `GET /storybook_preview/<component>?<arg>=<value>` renders one registered
  component with the query parameters parsed by each `Arg.Get`.
- The static Storybook build is served from `<Path>/storybook-static`.

## Parameter presets

Designers tune a set of arguments and save it as a named preset instead of
relying on the address-bar query string. Presets are persisted on the
server as JSON files, so they survive a refresh and a service restart on a
different port.

### Storage layout

The default store is a `FilePresetStore` rooted at `<Path>/presets`
(`./storybook-server/presets` with the default `Path`). One document is
written per component:

```text
<preset-dir>/
  Button.json
  Card.json
```

Each document is versioned and every preset carries a monotonic `revision`
used for optimistic concurrency:

```json
{
  "format": "templ-storybook-presets",
  "schemaVersion": 2,
  "component": "Button",
  "updatedAt": "2026-12-06T02:00:00Z",
  "presets": [
    {
      "name": "Primary",
      "revision": 3,
      "args": { "label": "Go", "count": 7, "enabled": true },
      "createdAt": "2026-12-06T02:00:00Z",
      "updatedAt": "2026-12-06T02:01:00Z"
    }
  ]
}
```

Writes are atomic (temp file plus rename). Older file shapes - a `presets`
object keyed by name with raw argument maps, preset wrappers without
revisions, a bare name-to-args map, or a bare preset array - are still read;
legacy presets get revision 1 and are rewritten in the current format on the
next save.

The directory can be overridden with `storybook.WithPresetDir(dir)`, or the
store replaced with `storybook.WithPresetStore(...)`. The same store instance
backs the management endpoints and the preview path, so the place presets are
saved is exactly the place preview reads them from.

### HTTP API

All routes honour `Storybook.RoutePrefix`.

| Method | Route | Purpose |
| --- | --- | --- |
| `GET` | `/storybook_presets` | List every registered component and its presets. |
| `GET` | `/storybook_presets/<component>` | List presets for one component. |
| `GET` | `/storybook_presets/<component>/<name>` | Fetch one preset. |
| `PUT`/`POST` | `/storybook_presets/<component>/<name>` | Create or update a preset. Body: `{"args": {...}, "expectedRevision": 3}`. |
| `DELETE` | `/storybook_presets/<component>/<name>` | Delete a preset; optional `?expectedRevision=3` or `If-Match: 3`. |
| `GET` | `/storybook_preview/<component>?preset=<name>` | Render the component with the preset's complete argument snapshot. |

A save carrying a stale `expectedRevision` (or `If-Match`) returns
`409 Conflict` with the current preset, so two tabs editing the same preset
detect the collision instead of the later write silently overwriting the
earlier one.

When a preview request carries query keys that the component does not declare
(for example a parameter string copied from another component), the server
returns a `400` HTML error page naming the unknown parameters and the accepted
ones instead of rendering an empty component. A missing `preset` name returns
a `404` error page.

Applying a preset encodes its values back into `url.Values` and runs them
through the same `Arg.Get` parsers as ordinary query parameters. Every
declared argument is present in the resulting query (saved value or `Arg`
default), and the document is read in one atomic step, so switching presets
never renders a half-old/half-new parameter set.

The generated `.storybook/preview.js` includes a small dependency-free preset
panel that lists, saves, switches and deletes presets from the Storybook
preview iframe and shows revision conflicts.

### Tests

The httptest group in `presets_test.go` drives the full `Storybook.ServeHTTP`
handler (including a restart over `httptest.Server` on a fresh port):

```sh
go test ./storybook/ -count=1 -v
go test ./storybook/ -count=1 -race
```
