# Back up and restore API data

The `api_data` volume contains the SQLite cache and search index. Both can be
rebuilt, but a backup avoids a cold cache and an index resync. Store backups
outside the server as well; a copy on the server does not protect against loss
of that server. This procedure stops the API, so visitors may see errors until
it restarts. Run it from `/opt/pypx` on the server.

Check the volume name with `docker compose config --volumes` and
`docker volume ls`. The commands below assume the default Compose project name,
`pypx`, and its `pypx_api_data` volume. Adjust the volume name if needed.

## Back up

```sh
docker compose stop api
docker run --rm -v pypx_api_data:/data:ro -v "$PWD":/backup \
  alpine:3.25 tar -C /data -czf /backup/api-data-backup.tar.gz .
docker compose up -d --wait
```

Keep the archive private: cached upstream data and database contents may be
sensitive. Copy it to protected off-server storage and check the transfer.
The archive includes SQLite WAL files; stopping the API before copying keeps
the databases consistent. If the archive command fails, restart the stack and
investigate before relying on that backup. Test restoration periodically on a
disposable volume before an emergency.

## Restore

Restoring replaces current cached data. Verify the archive and volume name
before proceeding. The API must remain stopped while the volume is changed.

```sh
docker compose stop api
docker run --rm -v pypx_api_data:/data -v "$PWD":/backup:ro \
  alpine:3.25 sh -c 'find /data -mindepth 1 -maxdepth 1 -exec rm -rf {} + && tar -C /data -xzf /backup/api-data-backup.tar.gz'
docker compose up -d --wait
```

Check `/api/health`, search and a package page through the public site after
restoring. If extraction fails, leave the API stopped and recover from a known
good backup instead of starting with partially restored files.
