export class Person {
  constructor(temp1, temp2) {
    const firstName = temp1;
    const lastName = temp2;
    this.firstName = firstName;
    this.lastName = lastName;
  }
  get fullName() {
    return this.firstName + " " + this.lastName;
  }
  set fullName(temp3) {
    const value = temp3;
    const parts = split(value, " ");
    let temp4;
    if (parts[0] != undefined && true) {
      const first = parts[0];
      temp4 = this.firstName = first;
    }
    temp4;
    let temp5;
    if (parts[1] != undefined && true) {
      const last = parts[1];
      temp5 = this.lastName = last;
    }
    temp5;
  }
}
export const person = new Person("John", "Doe");
export function main() {
  person.fullName = "Jane Smith";
}
export const name = person.fullName;
//# sourceMappingURL=./index.js.map
