# aws-ses-relay

A small SMTP server that sends mail through the Amazon SES API with the credentials of an IAM role.

Use it for an app that only speaks SMTP. SES's own SMTP endpoint needs a fixed username and password, and does
not accept the temporary credentials of a role.

It is a trimmed fork of [hardik-aws/aws-ses-relay](https://github.com/hardik-aws/aws-ses-relay). Metrics, the
admin server, rate limits, quota checks, IP filters and TLS are removed.

## Settings

| Variable | Default | Purpose |
|---|---|---|
| `SES_RELAY_ALLOW_FROM` | required | Addresses that may send, separated by commas. Both the SMTP sender and the `From` header must be on the list |
| `AWS_REGION` | required | Region of SES |
| `SES_RELAY_ADDR` | `127.0.0.1:1025` | Address to listen on |
| `SES_RELAY_CONFIG_SET` | none | SES configuration set |

AWS credentials come from the AWS SDK's default chain. For an endpoint like the one that the
[Roles Anywhere credential helper](https://github.com/aws/rolesanywhere-credential-helper) serves, set
`AWS_EC2_METADATA_SERVICE_ENDPOINT`.

The SMTP side has **no login and no TLS**. Let only the app reach it: listen on `127.0.0.1`, or put the relay and
the app alone on a Docker network. Never publish the port.

A message may have up to 50 recipients and 10 MB. The relay keeps no queue: when SES fails, the app gets an SMTP
error (4xx to retry later, 5xx for good).

## IAM policy

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Action": ["ses:SendEmail", "ses:SendRawEmail"],
    "Resource": "arn:aws:ses:REGION:ACCOUNT:identity/example.org",
    "Condition": {"StringEquals": {"ses:FromAddress": ["app@example.org", "alerts@example.org"]}}
  }]
}
```

The role needs the same senders as `SES_RELAY_ALLOW_FROM`. If the identity has a default configuration set, add its ARN to `Resource`.

## Image

`ghcr.io/satputekuldip/aws-ses-relay`, for amd64 and arm64. GitHub Actions tests, scans and publishes every push
to `main` and every `v*` tag. Pin the digest when you deploy.

## Development

```sh
go test ./...
docker build -t aws-ses-relay .
```

MIT licence, see [LICENSE.txt](LICENSE.txt).
