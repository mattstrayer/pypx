class Job:
    """A unit of work."""


class Engine[T: (int, str), *Ts]:
    """Run jobs.

    Attributes:
        retries: How often to retry.
    """

    retries: int = 3
    """How many times a failed job is retried."""

    def __init__(self, name: str):
        self.name = name
        """The engine name."""


def run[T](job: T, *args: object, **kwargs: object) -> T:
    """Run a job.

    Args:
        job: The job to run.
        *args: Positional arguments passed on.
        **kwargs: Keyword arguments passed on.

    Returns:
        The job's result.
    """
    return job
