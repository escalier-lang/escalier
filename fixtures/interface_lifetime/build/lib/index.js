export class Tally {
  constructor(temp1) {
    const source = temp1;
    this.source = source;
  }
  count() {
    return this.source.n;
  }
}
export function read(temp2) {
  const c = temp2;
  return c.count();
}
export function total(temp3) {
  const source = temp3;
  return read(new Tally(source));
}
//# sourceMappingURL=./index.js.map
