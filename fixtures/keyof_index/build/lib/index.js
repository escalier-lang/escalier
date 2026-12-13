export function pick(temp1, temp2) {
  const item = temp1;
  const key = temp2;
  return item[key];
}
export const name = pick({name: "a", id: 1}, "name");
//# sourceMappingURL=./index.js.map
