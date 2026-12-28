export declare interface Counter {
  count(): number;
}
export declare type Tally = {source: {n: number}, count(): number};
export declare const Tally: {new (source: {n: number}): Tally};
export declare function read(c: Counter): number;
export declare function total(source: {n: number}): number;
