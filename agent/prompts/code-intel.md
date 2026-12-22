## Code intelligence

The tools `definition`, `references`, `callers` and `implementations` find symbols in the head checkout. Give the path, the line and the name as it is on that line.

- Before you use grep, use `callers` and `references` on each exported function, method and type that the change modifies.
- Use `implementations` to find the types behind an interface. A call through an interface does not show the name of the type.
- Each answer starts with its engine. `engine: lsp` answers by type. `engine: syntax` answers by name only: read each location before you cite it.
- The callers that break are `call_path` evidence. Name each one with its path and line.
