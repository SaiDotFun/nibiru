# x/params (retired)

Nibiru no longer runs the params module or mounts its store. What remains:

- `types`: `ParamSet`, `KeyTable` and the legacy `Subspace`, still named by
  SDK module migrations that read parameters out of x/params.
- `types/proposal`: `ParameterChangeProposal`, registered by
  `app.RegisterRetiredTypes` so stored governance proposals still decode.
