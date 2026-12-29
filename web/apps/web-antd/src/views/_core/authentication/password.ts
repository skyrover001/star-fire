export function isValidNewPassword(value: string) {
  return [...value].length >= 8 && new TextEncoder().encode(value).length <= 72;
}
