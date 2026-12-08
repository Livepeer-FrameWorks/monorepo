export type Amount = {
  numerator: string;
  denominator: string;
  currency: string;
  unit: string;
};
export type WorkSummary = {
  resourceId: string;
  ip: string;
  region: string;
  profileKey: string;
  accountedAttempts: number;
  unaccountedSamples: number;
  dispatchedAttempts: number;
  dispatchedSourceMs: string;
  returnedAttempts: number;
  returnedPixels: string;
  acceptedSegments: number;
  acceptedSourceMs: string;
  acceptedPixels: string;
  acceptedRenditionMs: string;
  serviceChargeSamples: number;
  serviceCharge?: Amount;
  ticketCreditSamples: number;
  ticketCreditSent?: Amount;
  ticketCreditIncomplete?: boolean;
  ticketsSent: string;
  dispatchedDurationSamples: number;
  acceptedDurationSamples: number;
  acceptedOutputSamples: number;
};
export type WorkHistory = {
  scope: string;
  start: string;
  end: string;
  intervalSeconds: number;
  summaries: WorkSummary[];
  truncated: boolean;
  ticketCreditTruncated?: boolean;
};

function gcd(a: bigint, b: bigint): bigint {
  while (b) [a, b] = [b, a % b];
  return a;
}
export function addAmounts(left?: Amount, right?: Amount): Amount | undefined {
  if (!left) return right;
  if (!right) return left;
  if (left.currency !== right.currency || left.unit !== right.unit)
    throw new Error("Incompatible work accounting units");
  let numerator =
    BigInt(left.numerator) * BigInt(right.denominator) +
    BigInt(right.numerator) * BigInt(left.denominator);
  let denominator = BigInt(left.denominator) * BigInt(right.denominator);
  const divisor = gcd(numerator, denominator);
  numerator /= divisor;
  denominator /= divisor;
  return { ...left, numerator: String(numerator), denominator: String(denominator) };
}

export function sumWork(values: WorkSummary[]): WorkSummary | undefined {
  if (!values.length) return;
  const total: WorkSummary = {
    resourceId: values[0].resourceId,
    ip: "",
    region: "",
    profileKey: "",
    accountedAttempts: 0,
    unaccountedSamples: 0,
    dispatchedAttempts: 0,
    dispatchedSourceMs: "0",
    returnedAttempts: 0,
    returnedPixels: "0",
    acceptedSegments: 0,
    acceptedSourceMs: "0",
    acceptedPixels: "0",
    acceptedRenditionMs: "0",
    serviceChargeSamples: 0,
    ticketCreditSamples: 0,
    ticketsSent: "0",
    dispatchedDurationSamples: 0,
    acceptedDurationSamples: 0,
    acceptedOutputSamples: 0,
  };
  for (const value of values) {
    for (const field of [
      "accountedAttempts",
      "unaccountedSamples",
      "dispatchedAttempts",
      "returnedAttempts",
      "acceptedSegments",
      "serviceChargeSamples",
      "ticketCreditSamples",
      "dispatchedDurationSamples",
      "acceptedDurationSamples",
      "acceptedOutputSamples",
    ] as const)
      total[field] += value[field];
    for (const field of [
      "dispatchedSourceMs",
      "returnedPixels",
      "acceptedSourceMs",
      "acceptedPixels",
      "acceptedRenditionMs",
      "ticketsSent",
    ] as const)
      total[field] = String(BigInt(total[field]) + BigInt(value[field]));
    total.serviceCharge = addAmounts(total.serviceCharge, value.serviceCharge);
    total.ticketCreditSent = addAmounts(total.ticketCreditSent, value.ticketCreditSent);
    total.ticketCreditIncomplete ||= value.ticketCreditIncomplete;
  }
  if (total.ticketCreditIncomplete) total.ticketCreditSent = undefined;
  return total;
}

export function workMinutes(milliseconds: string): string {
  const hundredths = (BigInt(milliseconds) + 300n) / 600n;
  return `${hundredths / 100n}.${String(hundredths % 100n).padStart(2, "0")}`;
}

export function isPartialWork(total: WorkSummary): boolean {
  return (
    !!total.ticketCreditIncomplete ||
    total.unaccountedSamples > 0 ||
    total.serviceChargeSamples < total.dispatchedAttempts ||
    total.dispatchedDurationSamples < total.dispatchedAttempts ||
    total.acceptedDurationSamples < total.acceptedSegments ||
    total.acceptedOutputSamples < total.acceptedSegments
  );
}

export function workAmount(amount?: Amount): string {
  if (!amount) return "Not observed";
  if (amount.currency !== "ETH" || amount.unit !== "wei")
    return `${amount.numerator}/${amount.denominator} ${amount.currency}/${amount.unit}`;
  const numerator = BigInt(amount.numerator),
    denominator = BigInt(amount.denominator);
  if (numerator === 0n) return "0 ETH";
  const wei = numerator / denominator;
  if (wei === 0n) return "<1 wei";
  const whole = wei / 1000000000000000000n;
  const fraction = String(wei % 1000000000000000000n)
    .padStart(18, "0")
    .replace(/0+$/, "");
  return `${numerator % denominator ? "≈" : ""}${whole}${fraction ? `.${fraction}` : ""} ETH`;
}

export function compareWorkAmounts(left?: Amount, right?: Amount): number {
  if (!left || !right) return left ? -1 : right ? 1 : 0;
  if (left.currency !== right.currency || left.unit !== right.unit)
    return `${left.currency}/${left.unit}`.localeCompare(`${right.currency}/${right.unit}`);
  const difference =
    BigInt(right.numerator) * BigInt(left.denominator) -
    BigInt(left.numerator) * BigInt(right.denominator);
  return difference < 0n ? -1 : difference > 0n ? 1 : 0;
}
