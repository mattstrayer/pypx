from typing import overload

type Pair[K, V = int] = tuple[K, V]

@overload
def take[T](a: list[T], indices: int) -> T: ...
@overload
def take[T](a: list[T], indices: list[int]) -> list[T]: ...
