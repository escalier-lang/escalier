---
"@escalier/cli": patch
---

Importing an npm package reads the export statements in its `.d.ts` files. A package whose entry point writes `export { a, b as c }`, `export { a } from "./other"` or `export * from "./other"` exposes those names, and a relative specifier with a `.js`, `.mjs` or `.cjs` extension or naming a directory resolves to the matching declaration file. An export from another package, `export * as ns from`, and two reached files that declare the same top-level name fail the import with an error naming the file.
