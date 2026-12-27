#!/bin/sh
# Runs in the container: what a company's certificate team hands over, into the folder $1. The
# certificate names the control plane's address, its DNS name, and the two names by which the
# runner and an agent's connection reach it: 127.0.0.1 and control-plane.
set -eu
cd "$1"
request() { # request FILE NAME
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -subj "/O=Example Company/CN=$2" -keyout "$1.key" -out "$1.csr" 2>/dev/null
}
sign() { # sign FILE EXTENSIONS SIGNER...
  file=$1
  printf '%b' "$2" > extensions
  shift 2
  openssl x509 -req -in "$file.csr" -days 365 -extfile extensions -out "$file.pem" "$@" 2>/dev/null
}
authority='basicConstraints=critical,CA:true\nkeyUsage=critical,keyCertSign,cRLSign\n'
request root-ca "Example Company Root CA"
sign root-ca "$authority" -signkey root-ca.key
request intermediate-ca "Example Company Server CA"
sign intermediate-ca "$authority" -CA root-ca.pem -CAkey root-ca.key -CAcreateserial
request server llm.example.internal
sign server 'basicConstraints=CA:false\nextendedKeyUsage=serverAuth\nsubjectAltName=IP:192.0.2.10,IP:127.0.0.1,DNS:llm.example.internal,DNS:control-plane\n' \
  -CA intermediate-ca.pem -CAkey intermediate-ca.key -CAcreateserial
mv server.key server-key.pem
rm -f ./*.key ./*.csr ./*.srl extensions
