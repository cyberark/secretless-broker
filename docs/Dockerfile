FROM ruby:3.4.10-alpine3.24
RUN apk add --no-cache build-base
RUN gem update --system
RUN gem install bundler jekyll
RUN mkdir /src
COPY ./Gemfile** /src/
WORKDIR /src
RUN bundle install
