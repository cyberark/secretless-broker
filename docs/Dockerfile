FROM ruby:3-slim-trixie
RUN apt-get -y update && \
    apt-get -y install --only-upgrade perl-base && \
    rm -rf /var/lib/apt/lists/*
RUN gem update --system
RUN gem install bundler jekyll
RUN mkdir /src
COPY ./Gemfile** /src/
WORKDIR /src
RUN bundle install
