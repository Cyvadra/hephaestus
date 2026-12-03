export function adjacentUserMessage<T extends { id: number }>(items: T[], currentId: number | undefined, direction: -1 | 1): T | undefined {
  const index = items.findIndex(item => item.id === currentId)
  return index < 0 ? undefined : items[index + direction]
}
