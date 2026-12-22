---
"@escalier/cli": patch
---

Imports written in an npm package's `.d.ts` files are bound, so a package whose declarations read types from another package or a sibling file now type-checks. `@types/react` writes `import * as CSS from "csstype"` and reads `CSS.Properties`, and importing `react` now resolves those references. A default import of a package that has no `export default` reports that the package has no export named `default`, unless the package writes `export =`.
