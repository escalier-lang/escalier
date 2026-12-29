import { ValueType } from "@escalier/runtime";
declare type Box<T extends ValueType> = {value: T, getValue<U>(defaultValue: U): T | U};
declare const Box: {new <T extends ValueType>(value: T): Box<T>};
declare const box: Box<number>;
declare const a: number | string;
declare const b: number;
