/** Returns the host-injected window.morningKit runtime when present. */
export function getMorningKit(): MorningKitRuntime | undefined {
  return typeof window === "undefined" ? undefined : (window as { morningKit?: MorningKitRuntime }).morningKit;
}

/** Returns true when Morning injected window.morningKit and its singleton client. */
export function hasMorningKit(): boolean {
  return Boolean(getMorningKit()?.client);
}

/** Returns the host-provided singleton MorningClient from window.morningKit.client. */
export function getMorningClient(): MorningClient {
  const client = getMorningKit()?.client;
  if (!client) throw new Error("Morning Kit runtime is not available.");
  return client;
}

/** Returns window.morning when running inside a Morning sandboxed view, or undefined outside one. */
export function getMorningBridge(): MorningViewBridge | undefined {
  return typeof window === "undefined" ? undefined : (window as { morning?: MorningViewBridge }).morning;
}
