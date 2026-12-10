### feat(dashboard): capability editor on custom provider models

A compatible provider node's models now carry the same tune button the
registered grid has, so vision / reasoning / tool calling / context window and
the other editable capability fields can be pinned per model from the provider
detail page. The value is stored in `model_cap_overrides` under the node's
storage id, which is the key the editor and `GET /api/models/caps` already use.

- `ProviderModelsSection.svelte`: the tune button in the compatible-node row
  opens `ModelCapsEditorModal` and refreshes the row's capability chips after a
  save, mirroring the registered branch.
- `models_list_custom.go`: `appendLooseCustomModels` resolved a model's
  capability with the node's **prefix** while the editor stores the override
  under the node's **id**, so a pin made in the dashboard was silently ignored
  in `/v1/models`. It now resolves with the node id (identical for a registry
  provider, where the two are the same string), and thinking levels come from
  the same key.

Verified: new Go test `TestCustomModelCapabilityOverrideAppliesFromNodeID`
fails on the base (128000 / vision false) and passes with the fix
(777777 / vision true); new e2e `customProviderCaps.test.ts` drives the real
button in Chromium, fails on the base (no button) and passes with it, asserting
the saved override and the rendered vision chip.
